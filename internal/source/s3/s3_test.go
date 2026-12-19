package s3_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	s3api "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3/s3test"
)

func file(t *testing.T, path string, content []byte, alg manifest.Alg) manifest.File {
	t.Helper()
	h := alg.NewHasher(int64(len(content)))
	h.Write(content)
	f, err := manifest.NewFile(path, int64(len(content)), h.Digest())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func newBucket(t *testing.T, opts s3.Options) (*s3test.Server, *s3.Bucket) {
	t.Helper()
	srv := s3test.NewServer(t, "mirror")
	loc, err := s3.NewLocation("mirror", "/models/")
	if err != nil {
		t.Fatal(err)
	}
	return srv, s3.New(srv.Client(), loc, opts)
}

func TestLocation(t *testing.T) {
	d, _ := manifest.ParseDigest("sha256:" + strings.Repeat("ab", 32))
	for _, tc := range []struct{ uri, key string }{
		{"s3://b/p/q", "p/q/blobs/sha256/" + d.Hex()},
		{"s3://b/p/", "p/blobs/sha256/" + d.Hex()},
		{"s3://b", "blobs/sha256/" + d.Hex()},
	} {
		loc, err := s3.ParseURI(tc.uri)
		if err != nil {
			t.Fatal(err)
		}
		if got := loc.Key(d); got != tc.key {
			t.Errorf("%s: Key = %s, want %s", tc.uri, got, tc.key)
		}
		if again, _ := s3.ParseURI(loc.URI()); again != loc {
			t.Errorf("%s: URI() = %s does not parse back", tc.uri, loc.URI())
		}
	}
	for _, bad := range []string{"b/p", "s3://", "s3:///p"} {
		if _, err := s3.ParseURI(bad); err == nil {
			t.Errorf("ParseURI(%q) succeeded", bad)
		}
	}
}

func TestOpenReadsRange(t *testing.T) {
	srv, b := newBucket(t, s3.Options{})
	content := []byte("0123456789abcdef")
	f := file(t, "w.bin", content, manifest.SHA256)
	srv.PutObject("models/blobs/sha256/"+f.Digest.Hex(), content)

	for _, tc := range []struct{ off, n int64 }{{0, 16}, {3, 5}, {15, 1}, {4, 0}} {
		r, err := b.Open(context.Background(), f, tc.off, tc.n)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if want := content[tc.off : tc.off+tc.n]; !bytes.Equal(got, want) {
			t.Errorf("Open(%d, %d) = %q, want %q", tc.off, tc.n, got, want)
		}
	}
}

func TestOpenMapsErrors(t *testing.T) {
	srv, b := newBucket(t, s3.Options{})
	f := file(t, "w.bin", []byte("x"), manifest.SHA256)
	if _, err := b.Open(context.Background(), f, 0, 1); !errors.Is(err, source.ErrNotFound) {
		t.Errorf("missing key: err = %v, want ErrNotFound", err)
	}
	for _, tc := range []struct {
		status int
		code   string
		check  func(error) bool
	}{
		{http.StatusForbidden, "AccessDenied", func(err error) bool { return errors.Is(err, source.ErrUnauthorized) }},
		{http.StatusServiceUnavailable, "SlowDown", func(err error) bool { var r *source.RetryableError; return errors.As(err, &r) }},
		{http.StatusInternalServerError, "InternalError", func(err error) bool { var r *source.RetryableError; return errors.As(err, &r) }},
	} {
		srv.Fail(func(*http.Request) (int, string) { return tc.status, tc.code })
		_, err := b.Open(context.Background(), f, 0, 1)
		if !tc.check(err) {
			t.Errorf("%s: err = %v (%T)", tc.code, err, err)
		}
		if _, err := b.Has(context.Background(), f); !tc.check(err) {
			t.Errorf("%s: Has err = %v", tc.code, err)
		}
	}
}

func TestPut(t *testing.T) {
	large := bytes.Repeat([]byte("0123456789"), 1000) // 10 parts of 1000 bytes, at most 3 in memory
	for _, tc := range []struct {
		name    string
		content []byte
		alg     manifest.Alg
	}{
		{"multipart", large, manifest.SHA256},
		{"multipart, short last part", large[:9500], manifest.SHA256},
		{"one part", []byte(`{"a": 1}`), manifest.GitSHA1},
		{"empty", nil, manifest.GitSHA1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, b := newBucket(t, s3.Options{PartSize: 1000, MaxInFlight: 3})
			f := file(t, "dir/f", tc.content, tc.alg)
			ctx := context.Background()
			if has, err := b.Has(ctx, f); err != nil || has {
				t.Fatalf("before Put: Has = %v, %v", has, err)
			}
			if err := b.Put(ctx, f, bytes.NewReader(tc.content)); err != nil {
				t.Fatal(err)
			}
			got, ok := srv.Object("models/blobs/" + tc.alg.String() + "/" + f.Digest.Hex())
			if !ok || !bytes.Equal(got, tc.content) {
				t.Fatalf("object holds %d bytes (present %v), want the %d put", len(got), ok, len(tc.content))
			}
			if has, err := b.Has(ctx, f); err != nil || !has {
				t.Errorf("after Put: Has = %v, %v", has, err)
			}
			if n := srv.Pending(); n != 0 {
				t.Errorf("%d multipart uploads left open", n)
			}
		})
	}
}

func TestPutRejectsWrongBytes(t *testing.T) {
	large := bytes.Repeat([]byte("0123456789"), 1000)
	tampered := bytes.Clone(large)
	tampered[7777] ^= 1
	for _, tc := range []struct {
		name      string
		want, got []byte
		wantErr   error
		aborts    int
	}{
		{"multipart, flipped bit", large, tampered, s3.ErrDigestMismatch, 1},
		{"multipart, short body", large, large[:9999], io.ErrUnexpectedEOF, 1},
		{"one part, flipped bit", large[:500], tampered[7500:8000], s3.ErrDigestMismatch, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, b := newBucket(t, s3.Options{PartSize: 1000, MaxInFlight: 3})
			f := file(t, "w.bin", tc.want, manifest.SHA256)
			err := b.Put(context.Background(), f, bytes.NewReader(tc.got))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if keys := srv.Keys(); len(keys) != 0 {
				t.Errorf("objects visible after a failed Put: %v", keys)
			}
			if has, _ := b.Has(context.Background(), f); has {
				t.Error("Has reports the blob after a failed Put")
			}
			if srv.Pending() != 0 || srv.Aborts() != tc.aborts {
				t.Errorf("pending uploads %d, aborts %d; want 0 and %d", srv.Pending(), srv.Aborts(), tc.aborts)
			}
		})
	}
}

func TestPutAbortsWhenAPartFails(t *testing.T) {
	srv, b := newBucket(t, s3.Options{PartSize: 1000, MaxInFlight: 3})
	content := bytes.Repeat([]byte("0123456789"), 1000)
	f := file(t, "w.bin", content, manifest.SHA256)
	srv.Fail(func(r *http.Request) (int, string) {
		if r.URL.Query().Get("partNumber") == "4" {
			return http.StatusForbidden, "AccessDenied"
		}
		return 0, ""
	})
	if err := b.Put(context.Background(), f, bytes.NewReader(content)); !errors.Is(err, source.ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
	if len(srv.Keys()) != 0 || srv.Pending() != 0 {
		t.Errorf("objects %v, pending uploads %d after a failed part; want none", srv.Keys(), srv.Pending())
	}
}

func TestHasRejectsWrongSize(t *testing.T) {
	srv, b := newBucket(t, s3.Options{})
	f := file(t, "w.bin", []byte("abc"), manifest.SHA256)
	srv.PutObject("models/blobs/sha256/"+f.Digest.Hex(), []byte("ab"))
	if has, err := b.Has(context.Background(), f); err != nil || has {
		t.Errorf("Has = %v, %v for an object of the wrong size, want false", has, err)
	}
}

// One failed load, such as the instance metadata service not answering yet, must not fail every later mirror read.
func TestLazyClientRetriesAFailedLoad(t *testing.T) {
	loads := 0
	want := &s3api.Client{}
	get := s3.LazyClient(func() (*s3api.Client, error) {
		loads++
		if loads == 1 {
			return nil, errors.New("no region")
		}
		return want, nil
	})
	if _, err := get(); err == nil {
		t.Fatal("first call succeeded, want the load's error")
	}
	for range 2 {
		if c, err := get(); err != nil || c != want {
			t.Fatalf("get() = %p, %v after a failed load, want %p", c, err, want)
		}
	}
	if loads != 2 {
		t.Errorf("loaded %d times, want 2: once that failed, once kept", loads)
	}
}
