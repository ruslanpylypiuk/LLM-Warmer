package webhook

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	caLifetime   = 10 * 365 * 24 * time.Hour
	certLifetime = 365 * 24 * time.Hour
	renewBefore  = 30 * 24 * time.Hour
	syncInterval = time.Minute
	// clockSkew backdates every certificate, for clocks that disagree.
	clockSkew = time.Hour
	// caOverlap is how long a replaced CA stays in the webhook's CA bundle. A replica still serving a certificate the
	// old CA signed reads the new one within syncInterval.
	caOverlap = time.Hour

	caCertKey = "ca.crt"
	caKeyKey  = "ca.key"
)

// Certs keeps the webhook's own serving certificate, so installing needs no cert-manager. The Secret Name in Namespace
// holds a CA and a certificate it signed for the Service Name. Every replica runs Certs: whichever finds the Secret
// missing or due writes it, and the others read what it wrote. The CA outlives many certificates, so renewing one
// changes nothing for the API server, and a replica that still serves the old one stays trusted.
type Certs struct {
	// Reader reads the API server directly: the controller may not list Secrets or webhook configurations.
	Reader client.Reader
	Writer client.Writer
	// Name is the name of the Service, the Secret and the MutatingWebhookConfiguration.
	Namespace, Name string
	Now             func() time.Time
	Log             logr.Logger

	cert atomic.Pointer[tls.Certificate]
}

// GetCertificate is the webhook server's tls.Config.GetCertificate.
func (c *Certs) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if cert := c.cert.Load(); cert != nil {
		return cert, nil
	}
	return nil, errors.New("no serving certificate yet")
}

// NeedLeaderElection is false: every replica serves.
func (c *Certs) NeedLeaderElection() bool { return false }

// Start syncs until ctx ends. A failed sync keeps the certificate in use and is tried again.
func (c *Certs) Start(ctx context.Context) error {
	t := time.NewTicker(syncInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := c.Sync(ctx); err != nil && ctx.Err() == nil {
				c.Log.Error(err, "sync webhook certificate")
			}
		}
	}
}

// Sync makes the Secret hold a certificate that is valid for at least renewBefore, serves it, and puts its CA in the
// webhook configuration.
func (c *Certs) Sync(ctx context.Context) error {
	data, err := c.secret(ctx)
	if err != nil {
		return err
	}
	cert, err := tls.X509KeyPair(data[corev1.TLSCertKey], data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return err
	}
	c.cert.Store(&cert)

	var cfg admissionv1.MutatingWebhookConfiguration
	if err := c.Reader.Get(ctx, client.ObjectKey{Name: c.Name}, &cfg); err != nil {
		return err
	}
	patch := client.StrategicMergeFrom(cfg.DeepCopy())
	changed := false
	for i := range cfg.Webhooks {
		cc := &cfg.Webhooks[i].ClientConfig
		if want := c.bundle(data[caCertKey], cc.CABundle); !bytes.Equal(cc.CABundle, want) {
			cc.CABundle, changed = want, true
		}
	}
	if !changed {
		return nil
	}
	c.Log.Info("setting the webhook's CA bundle", "configuration", c.Name)
	return c.Writer.Patch(ctx, &cfg, patch)
}

// secret returns the data of a Secret that is not due for renewal, writing it first if need be. Losing a write to
// another replica means reading what that one wrote.
func (c *Certs) secret(ctx context.Context) (map[string][]byte, error) {
	for range 3 {
		var s corev1.Secret
		err := c.Reader.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: c.Name}, &s)
		missing := apierrors.IsNotFound(err)
		if err != nil && !missing {
			return nil, err
		}
		if !missing && c.usable(s.Data) {
			return s.Data, nil
		}
		data, err := c.renew(s.Data)
		if err != nil {
			return nil, err
		}
		if missing {
			s = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: c.Namespace, Name: c.Name}, Type: corev1.SecretTypeTLS, Data: data}
			err = c.Writer.Create(ctx, &s)
		} else {
			s.Data = data
			err = c.Writer.Update(ctx, &s)
		}
		switch {
		case err == nil:
			c.Log.Info("wrote a new webhook certificate", "secret", c.Name)
			return data, nil
		case !apierrors.IsAlreadyExists(err) && !apierrors.IsConflict(err):
			return nil, err
		}
	}
	return nil, fmt.Errorf("secret %s/%s keeps changing", c.Namespace, c.Name)
}

// bundle is the CA bundle a webhook should hold, given the one it holds: the CA in caPEM, and, until caOverlap after
// that CA was issued, every other unexpired certificate it holds already, so a CA it replaces stays trusted meanwhile.
func (c *Certs) bundle(caPEM, held []byte) []byte {
	b, _ := pem.Decode(caPEM)
	if b == nil {
		return caPEM
	}
	ca, err := x509.ParseCertificate(b.Bytes)
	if err != nil || !c.Now().Before(ca.NotBefore.Add(clockSkew+caOverlap)) {
		return caPEM
	}
	out := slices.Clone(caPEM)
	for p, rest := pem.Decode(held); p != nil; p, rest = pem.Decode(rest) {
		if old, err := x509.ParseCertificate(p.Bytes); err == nil && !old.Equal(ca) && c.Now().Before(old.NotAfter) {
			out = append(out, pem.EncodeToMemory(p)...)
		}
	}
	return out
}

func (c *Certs) dnsName() string { return c.Name + "." + c.Namespace + ".svc" }

// usable reports whether data's certificate is signed by its CA for the Service and not due for renewal.
func (c *Certs) usable(data map[string][]byte) bool {
	ca, _, err := parsePair(data[caCertKey], data[caKeyKey])
	if err != nil {
		return false
	}
	cert, _, err := parsePair(data[corev1.TLSCertKey], data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return false
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err = cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: c.dnsName(), CurrentTime: c.Now().Add(renewBefore)})
	return err == nil
}

// renew returns a new certificate, signed by the CA in old if that outlives it, and by a new CA otherwise.
func (c *Certs) renew(old map[string][]byte) (map[string][]byte, error) {
	notBefore := c.Now().Add(-clockSkew)
	notAfter := c.Now().Add(certLifetime)

	caPEM, caKeyPEM := old[caCertKey], old[caKeyKey]
	ca, caKey, err := parsePair(caPEM, caKeyPEM)
	if err != nil || !ca.IsCA || ca.NotAfter.Before(notAfter) {
		caPEM, caKeyPEM, err = issue(&x509.Certificate{
			Subject: pkix.Name{CommonName: c.Name + "-ca"}, NotBefore: notBefore, NotAfter: c.Now().Add(caLifetime),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		}, nil, nil)
		if err != nil {
			return nil, err
		}
		if ca, caKey, err = parsePair(caPEM, caKeyPEM); err != nil {
			return nil, err
		}
	}
	certPEM, keyPEM, err := issue(&x509.Certificate{
		Subject: pkix.Name{CommonName: c.dnsName()}, DNSNames: []string{c.dnsName()}, NotBefore: notBefore, NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca, caKey)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{caCertKey: caPEM, caKeyKey: caKeyPEM, corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM}, nil
}

// issue signs tmpl for a new key with parent's key, or with its own when parent is nil.
func issue(tmpl, parent *x509.Certificate, parentKey crypto.PrivateKey) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	if tmpl.SerialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127)); err != nil {
		return nil, nil, err
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}

func parsePair(certPEM, keyPEM []byte) (*x509.Certificate, crypto.PrivateKey, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, err
	}
	return pair.Leaf, pair.PrivateKey, nil
}
