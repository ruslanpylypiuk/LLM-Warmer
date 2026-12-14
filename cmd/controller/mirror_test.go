package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3/s3test"
)

const (
	repo   = "org/model"
	commit = "060db6499f32faf8b98477b0a26969ef7d8b9987"
)

// origin serves one commit of repo the way Hugging Face serves file reads, and counts them.
type origin struct {
	*httptest.Server
	files map[string][]byte
	mu    sync.Mutex
	reads int
}

func newOrigin(t *testing.T, files map[string][]byte) *origin {
	o := &origin{files: files}
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/"+repo+"/resolve/"+commit+"/")
		b, found := o.files[path]
		if !ok || !found {
			http.NotFound(w, r)
			return
		}
		o.mu.Lock()
		o.reads++
		o.mu.Unlock()
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
	}))
	t.Cleanup(o.Close)
	return o
}

func (o *origin) Reads() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.reads
}

func revisionOf(t *testing.T, files map[string][]byte) *v1alpha1.ModelRevision {
	t.Helper()
	var mf []manifest.File
	for path, b := range files {
		alg := manifest.GitSHA1
		if strings.HasSuffix(path, ".safetensors") {
			alg = manifest.SHA256
		}
		h := alg.NewHasher(int64(len(b)))
		h.Write(b)
		f, err := manifest.NewFile(path, int64(len(b)), h.Digest())
		if err != nil {
			t.Fatal(err)
		}
		mf = append(mf, f)
	}
	m, err := manifest.New(mf)
	if err != nil {
		t.Fatal(err)
	}
	rev := &v1alpha1.ModelRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "hf-0123456789abcdef"},
		Spec: v1alpha1.ModelRevisionSpec{
			Source:         v1alpha1.RevisionSource{HuggingFace: &v1alpha1.HuggingFaceCommit{Repo: repo, Commit: commit}},
			ManifestDigest: m.Digest().String(),
		},
	}
	for _, f := range m.Files() {
		rev.Spec.Files = append(rev.Spec.Files, v1alpha1.RevisionFile{Path: f.Path, Size: f.Size, Digest: f.Digest.String()})
	}
	return rev
}

func TestMirrorUploadsEachBlobOnce(t *testing.T) {
	weights := bytes.Repeat([]byte("weights!"), 10_000) // 80 kB: 20 parts of 4 KiB
	files := map[string][]byte{
		"model-00001-of-00002.safetensors": weights,
		"model-00002-of-00002.safetensors": weights[:30_001],
		"config.json":                      []byte(`{"a": 1}`),
		"copy/config.json":                 []byte(`{"a": 1}`), // same blob as config.json
		"empty.txt":                        nil,
	}
	org := newOrigin(t, files)
	srv := s3test.NewServer(t, "mirror")
	rev := revisionOf(t, files)
	kube := fake.NewClientBuilder().WithScheme(scheme()).WithObjects(rev).Build()
	hfc := hf.Client{HTTP: org.Client(), BaseURL: org.URL}
	loc, _ := s3.NewLocation("mirror", "modelwarm")
	dst := s3.New(srv.Client(), loc, s3.Options{PartSize: 4096, MaxInFlight: 4})
	ctx := context.Background()

	if err := mirrorRevision(ctx, kube, rev.Name, hfc, dst, 3); err != nil {
		t.Fatal(err)
	}
	m, err := rev.Spec.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	commits := srv.Commits()
	for _, f := range m.Files() {
		key := loc.Key(f.Digest)
		got, ok := srv.Object(key)
		if !ok || !bytes.Equal(got, files[f.Path]) {
			t.Errorf("%s: object %s holds %d bytes (present %v), want %d", f.Path, key, len(got), ok, f.Size)
		}
		if commits[key] != 1 {
			t.Errorf("%s: blob committed %d times, want 1", f.Path, commits[key])
		}
	}
	// The empty file needs no read.
	if len(commits) != 4 || org.Reads() != 3 {
		t.Errorf("%d blobs committed after %d origin reads, want 4 and 3", len(commits), org.Reads())
	}

	if err := mirrorRevision(ctx, kube, rev.Name, hfc, dst, 3); err != nil {
		t.Fatal(err)
	}
	if again := srv.Commits(); len(again) != 4 || org.Reads() != 3 {
		t.Errorf("second run: commits %v, %d origin reads; want no new uploads and no reads", again, org.Reads())
	}
	for _, n := range srv.Commits() {
		if n != 1 {
			t.Errorf("second run re-uploaded a blob: %v", srv.Commits())
			break
		}
	}
}

func TestMirrorResumesAfterAFailure(t *testing.T) {
	files := map[string][]byte{"a.safetensors": bytes.Repeat([]byte("a"), 10_000), "b.json": []byte("b")}
	org := newOrigin(t, files)
	srv := s3test.NewServer(t, "mirror")
	rev := revisionOf(t, files)
	kube := fake.NewClientBuilder().WithScheme(scheme()).WithObjects(rev).Build()
	hfc := hf.Client{HTTP: org.Client(), BaseURL: org.URL}
	loc, _ := s3.NewLocation("mirror", "")
	dst := s3.New(srv.Client(), loc, s3.Options{PartSize: 4096})

	srv.Fail(func(r *http.Request) (int, string) {
		if r.URL.Query().Has("uploads") {
			return http.StatusServiceUnavailable, "SlowDown"
		}
		return 0, ""
	})
	if err := mirrorRevision(context.Background(), kube, rev.Name, hfc, dst, 1); err == nil {
		t.Fatal("first run succeeded while S3 refused multipart uploads")
	}
	if _, ok := srv.Commits()[loc.Key(mustDigest(t, rev, "a.safetensors"))]; ok {
		t.Fatal("the large file was committed while S3 refused multipart uploads")
	}
	srv.Fail(nil)
	if err := mirrorRevision(context.Background(), kube, rev.Name, hfc, dst, 1); err != nil {
		t.Fatal(err)
	}
	// A blob the failed run committed is not uploaded again.
	for key, n := range srv.Commits() {
		if n != 1 {
			t.Errorf("%s committed %d times, want 1", key, n)
		}
	}
	if len(srv.Commits()) != 2 {
		t.Errorf("commits %v, want both blobs", srv.Commits())
	}
}

func mustDigest(t *testing.T, rev *v1alpha1.ModelRevision, path string) manifest.Digest {
	t.Helper()
	for _, f := range rev.Spec.Files {
		if f.Path == path {
			d, err := manifest.ParseDigest(f.Digest)
			if err != nil {
				t.Fatal(err)
			}
			return d
		}
	}
	t.Fatalf("no file %s", path)
	return manifest.Digest{}
}
