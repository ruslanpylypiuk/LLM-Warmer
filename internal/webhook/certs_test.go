package webhook

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var start = time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

type certEnv struct {
	c      client.Client
	now    time.Time
	writes int
}

func newCertEnv(t *testing.T) *certEnv {
	e := &certEnv{now: start}
	e.c = fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithObjects(&admissionv1.MutatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "mw"},
			Webhooks:   []admissionv1.MutatingWebhook{{Name: "pods.modelwarm.io"}},
		}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
				e.writes++
				return c.Create(ctx, o, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
				e.writes++
				return c.Update(ctx, o, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
				e.writes++
				return c.Patch(ctx, o, p, opts...)
			},
		}).Build()
	return e
}

func (e *certEnv) replica() *Certs {
	return &Certs{Reader: e.c, Writer: e.c, Namespace: "ns", Name: "mw", Now: func() time.Time { return e.now }, Log: logr.Discard()}
}

func (e *certEnv) sync(t *testing.T, c *Certs) {
	t.Helper()
	if err := c.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.trusted(t, c)
}

func (e *certEnv) caBundle(t *testing.T) []byte {
	t.Helper()
	var cfg admissionv1.MutatingWebhookConfiguration
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: "mw"}, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg.Webhooks[0].ClientConfig.CABundle
}

// trusted checks c's certificate as the API server would: against the CA bundle, for the Service's name.
func (e *certEnv) trusted(t *testing.T, c *Certs) {
	t.Helper()
	cert, err := c.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(e.caBundle(t)) {
		t.Fatal("the configuration has no CA bundle")
	}
	if _, err := cert.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "mw.ns.svc", CurrentTime: e.now}); err != nil {
		t.Fatal(err)
	}
}

func TestReplicasShareOneCertificate(t *testing.T) {
	e := newCertEnv(t)
	a, b := e.replica(), e.replica()
	e.sync(t, a)
	if e.writes != 2 {
		t.Errorf("first sync made %d writes, want the Secret and the CA bundle", e.writes)
	}
	e.sync(t, b)
	e.sync(t, a)
	if e.writes != 2 {
		t.Errorf("%d writes after all was in place, want 2", e.writes)
	}
	if !bytes.Equal(a.cert.Load().Certificate[0], b.cert.Load().Certificate[0]) {
		t.Error("the replicas serve different certificates")
	}
}

func TestLostRaceReadsTheWinnersSecret(t *testing.T) {
	e := newCertEnv(t)
	winner, loser := e.replica(), e.replica()
	raced := false
	loser.Reader = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, k, o, opts...)
			if _, ok := o.(*corev1.Secret); ok && !raced {
				raced = true
				e.sync(t, winner)
			}
			return err
		},
	})
	e.sync(t, loser)
	if !bytes.Equal(winner.cert.Load().Certificate[0], loser.cert.Load().Certificate[0]) {
		t.Error("the loser serves its own certificate")
	}
}

func TestRenewalKeepsTheCAUntilItIsTooOld(t *testing.T) {
	e := newCertEnv(t)
	a, late := e.replica(), e.replica()
	e.sync(t, a)
	e.sync(t, late)
	ca, first := e.caBundle(t), a.cert.Load()

	e.now = start.Add(certLifetime - renewBefore - time.Hour)
	e.sync(t, a)
	if a.cert.Load().Leaf.SerialNumber.Cmp(first.Leaf.SerialNumber) != 0 {
		t.Error("renewed too early")
	}
	e.now = start.Add(certLifetime - renewBefore + time.Hour)
	e.sync(t, a)
	if a.cert.Load().Leaf.SerialNumber.Cmp(first.Leaf.SerialNumber) == 0 {
		t.Error("not renewed")
	}
	if !bytes.Equal(ca, e.caBundle(t)) {
		t.Error("renewing the certificate changed the CA")
	}
	e.trusted(t, late) // it has not seen the new certificate yet

	e.now = start.Add(caLifetime - certLifetime + time.Hour)
	e.sync(t, a)
	if bytes.Equal(ca, e.caBundle(t)) {
		t.Error("the CA would expire before the certificate it signed")
	}
}

// A replica picks up a new Secret within a minute, so for a while after the CA changes some still serve a certificate
// the old CA signed.
func TestNewCAKeepsTheOldOneTrustedForAWhile(t *testing.T) {
	e := newCertEnv(t)
	a, late := e.replica(), e.replica()
	e.sync(t, a)
	// The last certificate the first CA signs, as the CA outlives it by less than another one's lifetime.
	e.now = start.Add(caLifetime - certLifetime - time.Hour)
	e.sync(t, a)
	e.sync(t, late)
	old := e.caBundle(t)

	e.now = start.Add(caLifetime - renewBefore)
	e.sync(t, a)
	if bytes.Equal(old, e.caBundle(t)) {
		t.Fatal("the CA did not change")
	}
	e.trusted(t, late)
	e.sync(t, late)
	writes := e.writes
	e.sync(t, a)
	if e.writes != writes {
		t.Errorf("a sync with nothing new made %d writes", e.writes-writes)
	}

	e.now = e.now.Add(caOverlap)
	e.sync(t, a)
	if n := len(certsIn(t, e.caBundle(t))); n != 1 {
		t.Errorf("the CA bundle holds %d certificates once the overlap ended, want the new CA alone", n)
	}
}

func certsIn(t *testing.T, bundle []byte) []*x509.Certificate {
	t.Helper()
	var out []*x509.Certificate
	for b, rest := pem.Decode(bundle); b != nil; b, rest = pem.Decode(rest) {
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func TestRepairs(t *testing.T) {
	for name, damage := range map[string]func(*corev1.Secret, *admissionv1.MutatingWebhookConfiguration){
		"CA bundle wiped": func(_ *corev1.Secret, c *admissionv1.MutatingWebhookConfiguration) {
			c.Webhooks[0].ClientConfig.CABundle = nil
		},
		"Secret emptied": func(s *corev1.Secret, _ *admissionv1.MutatingWebhookConfiguration) { s.Data = nil },
		"key overwritten": func(s *corev1.Secret, _ *admissionv1.MutatingWebhookConfiguration) {
			s.Data["tls.key"] = s.Data["ca.key"]
		},
		"CA key is garbage": func(s *corev1.Secret, _ *admissionv1.MutatingWebhookConfiguration) { s.Data["ca.key"] = []byte("x") },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e := newCertEnv(t)
			c := e.replica()
			e.sync(t, c)
			var s corev1.Secret
			var cfg admissionv1.MutatingWebhookConfiguration
			if err := e.c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "mw"}, &s); err != nil {
				t.Fatal(err)
			}
			if err := e.c.Get(ctx, client.ObjectKey{Name: "mw"}, &cfg); err != nil {
				t.Fatal(err)
			}
			damage(&s, &cfg)
			if err := e.c.Update(ctx, &s); err != nil {
				t.Fatal(err)
			}
			if err := e.c.Update(ctx, &cfg); err != nil {
				t.Fatal(err)
			}
			e.sync(t, c)
		})
	}
}
