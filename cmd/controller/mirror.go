package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/mirror"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
)

// mirrorMain is the body of a mirror Job: it copies one ModelRevision from Hugging Face into the mirror bucket.
// The controller starts it; running it by hand against a kubeconfig works too.
func mirrorMain(args []string) error {
	fs := flag.NewFlagSet("mirror", flag.ExitOnError)
	revision := fs.String("revision", "", "ModelRevision to copy")
	bucket := fs.String("bucket", "", "mirror bucket")
	prefix := fs.String("prefix", "", "key prefix in the mirror bucket")
	hfEndpoint := fs.String("hf-endpoint", hf.DefaultBaseURL, "Hugging Face endpoint")
	tokenFile := fs.String("token-file", "", "file holding a Hugging Face token; empty reads public repos only")
	workers := fs.Int("workers", mirror.DefaultCopyWorkers, "files copied at the same time")
	fs.Parse(args)
	if *revision == "" {
		return errors.New("--revision is required")
	}
	loc, err := s3.NewLocation(*bucket, *prefix)
	if err != nil {
		return err
	}
	var token string
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			return err
		}
		token = strings.TrimSpace(string(b))
	}
	ctx := ctrl.SetupSignalHandler()
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	kube, err := client.New(cfg, client.Options{Scheme: scheme()})
	if err != nil {
		return err
	}
	s3c, err := s3.LoadClient(ctx)
	if err != nil {
		return err
	}
	// No client timeout: one request streams a whole file. The Job's deadline bounds a hung read.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = time.Minute
	transport.MaxIdleConnsPerHost = *workers
	hfc := hf.Client{HTTP: &http.Client{Transport: transport}, BaseURL: *hfEndpoint, Token: token}
	return mirrorRevision(ctx, kube, *revision, hfc, s3.New(s3c, loc, s3.Options{}), *workers)
}

func mirrorRevision(ctx context.Context, kube client.Reader, name string, hfc hf.Client, dst *s3.Bucket, workers int) error {
	var rev v1alpha1.ModelRevision
	if err := kube.Get(ctx, types.NamespacedName{Name: name}, &rev); err != nil {
		return err
	}
	m, err := rev.Spec.Manifest()
	if err != nil {
		return fmt.Errorf("revision %s: %w", name, err)
	}
	src := rev.Spec.Source.HuggingFace
	slog.Info("mirroring", "revision", name, "repo", src.Repo, "commit", src.Commit, "files", m.Len(), "bytes", m.Size(), "to", dst.Location().URI())
	start := time.Now()
	stats, err := mirror.Copy(ctx, m, hfc.Source(src.Repo, src.Commit), dst, workers)
	secs := time.Since(start).Seconds()
	slog.Info("mirror done", "revision", name, "blobs", stats.Blobs, "uploaded", stats.Uploaded, "uploadedBytes", stats.UploadedBytes,
		"seconds", fmt.Sprintf("%.1f", secs), "MBps", fmt.Sprintf("%.0f", float64(stats.UploadedBytes)/1e6/secs), "err", err)
	return err
}
