package hf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

const (
	qwenCommit  = "060db6499f32faf8b98477b0a26969ef7d8b9987"
	llamaCommit = "d04e592bb4f6aa9cfee91e2e20afa771667e1d4b"
	goodToken   = "hf_good"
)

// gatedSmall is a synthetic gated repo with no LFS file. __init__.py is empty.
const gatedSmall = `{"sha": "0123456789abcdef0123456789abcdef01234567", "gated": "auto", "siblings": [
	{"rfilename": "README.md", "blobId": "1111111111111111111111111111111111111111", "size": 9},
	{"rfilename": "__init__.py", "blobId": "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391", "size": 0},
	{"rfilename": "config.json", "blobId": "2222222222222222222222222222222222222222", "size": 11}]}`

// fixtureHub replays responses recorded from huggingface.co on 14 Dec 2026, plus a synthetic 429, the synthetic
// gated repo "org/gated-small", and a small repo "org/files" whose file reads redirect to a CDN path, as real LFS
// reads do.
type fixtureHub struct {
	*httptest.Server
	files map[string][]byte

	mu          sync.Mutex
	requests    []string
	originAuth  []string
	rangeHeader []string
}

func newHub(t *testing.T) *fixtureHub {
	t.Helper()
	h := &fixtureHub{files: map[string][]byte{"w.bin": bytes.Repeat([]byte("0123456789"), 100_000), "dir/a b.txt": []byte("spaced")}}
	mux := http.NewServeMux()
	recorded := func(name string, status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("blobs") != "true" {
				http.Error(w, "missing blobs=true", http.StatusBadRequest)
				return
			}
			b, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Error(err)
			}
			w.WriteHeader(status)
			_, _ = w.Write(b)
		}
	}
	mux.Handle("GET /api/models/Qwen/Qwen2.5-0.5B/revision/main", recorded("qwen2.5-0.5b-main.json", http.StatusOK))
	mux.Handle("GET /api/models/meta-llama/Llama-3.1-8B/revision/main", recorded("llama-3.1-8b-main.json", http.StatusOK))
	mux.Handle("GET /api/models/Qwen/Qwen2.5-0.5B/revision/does-not-exist", recorded("missing-revision.json", http.StatusNotFound))
	mux.HandleFunc("GET /api/models/busy/repo/revision/main", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	})
	mux.HandleFunc("GET /api/models/org/gated-small/revision/main", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, gatedSmall)
	})
	// As on huggingface.co, a gated repo serves README.md and LICENSE to anyone and every other file only to an
	// account with access. A file's content is its path, but __init__.py is empty.
	for _, repo := range []string{"meta-llama/Llama-3.1-8B", "org/gated-small"} {
		mux.HandleFunc("/"+repo+"/resolve/{commit}/{path...}", func(w http.ResponseWriter, r *http.Request) {
			p := r.PathValue("path")
			switch {
			case p != "README.md" && p != "LICENSE" && r.Header.Get("Authorization") != "Bearer "+goodToken:
				msg := "Access to model " + repo + " is restricted. You must have access to it and be authenticated to access it. Please log in."
				w.Header().Set("X-Error-Code", "GatedRepo")
				w.Header().Set("X-Error-Message", msg)
				http.Error(w, msg, http.StatusUnauthorized)
			case p == "__init__.py":
				// RFC 9110 makes any range of an empty file unsatisfiable. Go's ServeContent answers 200 instead.
				w.Header().Set("Content-Range", "bytes */0")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			default:
				http.ServeContent(w, r, "", time.Time{}, strings.NewReader(p))
			}
		})
	}
	mux.HandleFunc("GET /org/files/resolve/{commit}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.originAuth = append(h.originAuth, r.Header.Get("Authorization"))
		h.mu.Unlock()
		if _, ok := h.files[r.PathValue("path")]; !ok {
			w.Header().Set("X-Error-Code", "EntryNotFound")
			http.Error(w, "Entry not found", http.StatusNotFound)
			return
		}
		http.Redirect(w, r, "/cdn/"+r.PathValue("path"), http.StatusFound)
	})
	mux.HandleFunc("GET /cdn/{path...}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.rangeHeader = append(h.rangeHeader, r.Header.Get("Range"))
		h.mu.Unlock()
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(h.files[r.PathValue("path")]))
	})
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.requests = append(h.requests, r.Method+" "+r.URL.Path)
		h.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	return h
}

// takeRequests returns the requests the hub has seen since the last call.
func (h *fixtureHub) takeRequests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.requests
	h.requests = nil
	return r
}

func (h *fixtureHub) client(token string) *Client {
	return &Client{HTTP: h.Server.Client(), BaseURL: h.URL, Token: token}
}

func TestResolvePublicRepo(t *testing.T) {
	hub := newHub(t)
	commit, m, err := hub.client("").Resolve(context.Background(), "Qwen/Qwen2.5-0.5B", "main", []string{"*.json", "*.safetensors", "*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if commit != qwenCommit {
		t.Errorf("commit = %s, want %s", commit, qwenCommit)
	}
	var got []string
	for _, f := range m.Files() {
		got = append(got, f.Path+" "+f.Digest.String())
	}
	want := []string{
		"config.json gitsha1:141506237b9022c4ab3e01734cfafb9310b57d2d",
		"generation_config.json gitsha1:cbbb3133034e192527e5321b4c679154e4819ab8",
		"merges.txt gitsha1:20024bfe7c83998e9aeaf98a0cd6a2ce6306c2f0",
		"model.safetensors sha256:88c142557820ccad55bb59756bfcfcf891de9cc6202816bd346445188a0ed342",
		"tokenizer.json gitsha1:443909a61d429dff23010e5bddd28ff530edda00",
		"tokenizer_config.json gitsha1:ba7e4c5637b9732dadcd66286ce48334e8b31e9e",
		"vocab.json gitsha1:4783fe10ac3adce15ac8f358ef5462739852c569",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("manifest:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if want := int64(681 + 138 + 1671839 + 988097824 + 7031645 + 7228 + 2776833); m.Size() != want {
		t.Errorf("Size() = %d, want %d", m.Size(), want)
	}
	if got, want := hub.takeRequests(), []string{"GET /api/models/Qwen/Qwen2.5-0.5B/revision/main"}; !slices.Equal(got, want) {
		t.Errorf("requests = %q, want only %q: a public repo needs no access check", got, want)
	}
}

func TestResolveGatedRepoChecksAccess(t *testing.T) {
	hub := newHub(t)
	// README.md and LICENSE are public and sort before every gated file. The last include has no LFS file.
	for _, include := range [][]string{nil, {"README.md", "*.json", "*.safetensors"}, {"LICENSE", "*.safetensors"}, {"README.md", "*.json"}} {
		for _, token := range []string{"", "hf_wrong"} {
			_, _, err := hub.client(token).Resolve(context.Background(), "meta-llama/Llama-3.1-8B", "main", include)
			if !errors.Is(err, source.ErrUnauthorized) || !strings.Contains(err.Error(), "restricted") {
				t.Errorf("include %q, token %q: err = %v, want ErrUnauthorized with the hub's message", include, token, err)
			}
		}
	}
	if _, m, err := hub.client(goodToken).Resolve(context.Background(), "meta-llama/Llama-3.1-8B", "main", []string{"README.md", "*.json", "*.safetensors"}); err != nil || m.Len() != 12 {
		t.Errorf("good token, README.md first: %d files, err %v, want 12 files", m.Len(), err)
	}
	hub.takeRequests()
	commit, m, err := hub.client(goodToken).Resolve(context.Background(), "meta-llama/Llama-3.1-8B", "main", []string{"original/*", "config.json"})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(hub.takeRequests()); n != 2 {
		t.Errorf("good token: %d requests, want 2: the API call and one file read", n)
	}
	if commit != llamaCommit {
		t.Errorf("commit = %s, want %s", commit, llamaCommit)
	}
	var paths []string
	for _, f := range m.Files() {
		paths = append(paths, f.Path)
	}
	// "config.json" matches by base name only; "original/*" matches full paths.
	if want := "config.json original/consolidated.00.pth original/params.json original/tokenizer.model"; strings.Join(paths, " ") != want {
		t.Errorf("paths = %v, want %s", paths, want)
	}
}

func TestResolveGatedRepoWithoutLFSChecksEveryFile(t *testing.T) {
	hub := newHub(t)
	for _, token := range []string{"", "hf_wrong"} {
		_, _, err := hub.client(token).Resolve(context.Background(), "org/gated-small", "main", nil)
		if !errors.Is(err, source.ErrUnauthorized) {
			t.Errorf("token %q: err = %v, want ErrUnauthorized", token, err)
		}
	}
	if _, m, err := hub.client(goodToken).Resolve(context.Background(), "org/gated-small", "main", nil); err != nil || m.Len() != 3 {
		t.Errorf("good token: %d files, err %v, want 3 files", m.Len(), err)
	}
	// Anyone may read README.md, so a manifest of it alone needs no token.
	if _, m, err := hub.client("").Resolve(context.Background(), "org/gated-small", "main", []string{"README.md"}); err != nil || m.Len() != 1 {
		t.Errorf("README.md only, no token: %d files, err %v, want 1 file", m.Len(), err)
	}
}

func TestResolveErrors(t *testing.T) {
	hub := newHub(t)
	c := hub.client("")
	if _, _, err := c.Resolve(context.Background(), "Qwen/Qwen2.5-0.5B", "does-not-exist", nil); !errors.Is(err, source.ErrNotFound) || !strings.Contains(err.Error(), "Invalid rev id") {
		t.Errorf("missing revision: err = %v, want ErrNotFound with the hub's message", err)
	}
	_, _, err := c.Resolve(context.Background(), "busy/repo", "main", nil)
	var retry *source.RetryableError
	if !errors.As(err, &retry) || retry.After != 7*time.Second {
		t.Errorf("429: err = %v, want RetryableError after 7s", err)
	}
	for _, tc := range []struct{ repo, rev, include string }{
		{"../etc", "main", ""},
		{"a/b/c", "main", ""},
		{"Qwen/Qwen2.5-0.5B", "", ""},
		{"Qwen/Qwen2.5-0.5B", "main", "["},
	} {
		var include []string
		if tc.include != "" {
			include = []string{tc.include}
		}
		if _, _, err := c.Resolve(context.Background(), tc.repo, tc.rev, include); err == nil {
			t.Errorf("Resolve(%q, %q, %q) succeeded, want error", tc.repo, tc.rev, tc.include)
		}
	}
}

func file(t *testing.T, p string, b []byte) manifest.File {
	t.Helper()
	h := manifest.SHA256.NewHasher(int64(len(b)))
	h.Write(b)
	f, err := manifest.NewFile(p, int64(len(b)), h.Digest())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSourceReadsRangesThroughRedirect(t *testing.T) {
	hub := newHub(t)
	src := hub.client(goodToken).Source("org/files", qwenCommit)
	w := hub.files["w.bin"]
	for _, rg := range [][2]int64{{0, 10}, {12345, 54321}, {int64(len(w)) - 3, 3}} {
		rc, err := src.Open(context.Background(), file(t, "w.bin", w), rg[0], rg[1])
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || !bytes.Equal(got, w[rg[0]:rg[0]+rg[1]]) {
			t.Errorf("range %v: got %d bytes (err %v), want %d matching bytes", rg, len(got), err, rg[1])
		}
	}
	hub.mu.Lock()
	auth, rangeHeader := hub.originAuth[0], hub.rangeHeader[1]
	hub.mu.Unlock()
	if auth != "Bearer "+goodToken {
		t.Errorf("origin saw Authorization %q, want the bearer token", auth)
	}
	if rangeHeader != "bytes=12345-66665" {
		t.Errorf("CDN saw Range %q after redirect, want bytes=12345-66665", rangeHeader)
	}
	spaced := hub.files["dir/a b.txt"]
	rc, err := src.Open(context.Background(), file(t, "dir/a b.txt", spaced), 0, int64(len(spaced)))
	if err != nil {
		t.Fatalf("path with a space: %v", err)
	}
	rc.Close()
	if _, err := src.Open(context.Background(), file(t, "gone.bin", []byte("x")), 0, 1); !errors.Is(err, source.ErrNotFound) {
		t.Errorf("missing file: err = %v, want ErrNotFound", err)
	}
}

func TestStoreEnsureOverHTTP(t *testing.T) {
	hub := newHub(t)
	files := []manifest.File{file(t, "w.bin", hub.files["w.bin"]), file(t, "dir/a b.txt", hub.files["dir/a b.txt"])}
	m, err := manifest.New(files)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rev, _ := manifest.ParseRevisionName("files")
	if err := s.Ensure(context.Background(), rev, m, hub.client("").Source("org/files", qwenCommit), store.EnsureOptions{ChunkSize: 100_000}); err != nil {
		t.Fatal(err)
	}
	p, err := s.Path(rev)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(p, "w.bin")); !bytes.Equal(got, hub.files["w.bin"]) {
		t.Error("w.bin differs after Ensure over HTTP")
	}
	resolves := 0
	for _, r := range hub.takeRequests() {
		if strings.Contains(r, "/resolve/") {
			resolves++
		}
	}
	// w.bin is 10 chunks, read from the address on the hub's own host that /resolve/ redirects to.
	if resolves != 2 {
		t.Errorf("%d requests to /resolve/, want 2: one per file", resolves)
	}
}

// The token goes only to the host it was meant for. Go's own redirect policy keeps it for subdomains, such as a CDN
// under the hub's domain, which serves presigned URLs and needs no token.
func TestTokenFollowsRedirectsOnlyOnTheSameHost(t *testing.T) {
	body := []byte("weights")
	var mu sync.Mutex
	auth := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host == "hub.test" && strings.HasSuffix(r.URL.Path, "/same.bin"):
			http.Redirect(w, r, "/blobs/same", http.StatusFound)
		case r.Host == "hub.test" && strings.HasSuffix(r.URL.Path, "/sub.bin"):
			http.Redirect(w, r, "http://cdn.hub.test/blobs/sub", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/blobs/"):
			mu.Lock()
			auth[r.Host+r.URL.Path] = r.Header.Get("Authorization")
			mu.Unlock()
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	// Every host name reaches the test server.
	transport := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}}
	c := &Client{HTTP: &http.Client{Transport: transport}, BaseURL: "http://hub.test", Token: goodToken}
	src := c.Source("org/files", qwenCommit)
	for _, p := range []string{"same.bin", "sub.bin"} {
		rc, err := src.Open(t.Context(), file(t, p, body), 0, int64(len(body)))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		rc.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if got := auth["hub.test/blobs/same"]; got != "Bearer "+goodToken {
		t.Errorf("same-host redirect got Authorization %q, want the bearer token", got)
	}
	if got, ok := auth["cdn.hub.test/blobs/sub"]; !ok || got != "" {
		t.Errorf("redirect to a subdomain got Authorization %q (reached: %v), want none", got, ok)
	}
}

// A redirect from https to plain http on the same host would send the token in clear text.
func TestTokenIsNotSentOverAPlainHTTPRedirect(t *testing.T) {
	body := []byte("weights")
	var mu sync.Mutex
	auth, reached := "", false
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth, reached = r.Header.Get("Authorization"), true
		mu.Unlock()
		_, _ = w.Write(body)
	}))
	t.Cleanup(plain.Close)
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://hub.test/blobs/down", http.StatusFound)
	}))
	t.Cleanup(hub.Close)
	// hub.test:443 reaches the TLS server, hub.test:80 the plain one. The test certificate names example.com.
	transport := hub.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		to := plain.Listener.Addr().String()
		if strings.HasSuffix(addr, ":443") {
			to = hub.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, to)
	}
	c := &Client{HTTP: &http.Client{Transport: transport}, BaseURL: "https://hub.test", Token: goodToken}
	rc, err := c.Source("org/files", qwenCommit).Open(t.Context(), file(t, "down.bin", body), 0, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	mu.Lock()
	defer mu.Unlock()
	if !reached || auth != "" {
		t.Errorf("plain http redirect got Authorization %q (reached: %v), want none", auth, reached)
	}
}

// cdnHub stands for the Hub at hub.test and its CDN at cdn.test, on one server. /resolve/ of org/files, and of the
// gated org/gated, redirects to a CDN address signed with the current key, and the CDN takes that key only, as it
// refuses an address that expired. org/renamed redirects to org/files on the same host first, as the Hub does for a
// renamed repo. org/direct answers with the bytes itself, as a proxy may. org/badloc and org/loop redirect where no
// client can follow.
type cdnHub struct {
	files     map[string][]byte
	transport *http.Transport

	mu sync.Mutex
	// key signs the addresses /resolve/ gives. The CDN moves to the next key at read expireAfter+1, if set, and with
	// refuse set takes no key.
	key, expireAfter, cdnReads int
	refuse, cdnDown            bool
	// delay slows every /resolve/ answer. hold, when set, is closed by the next /resolve/ request, which then waits
	// for its caller to give up.
	delay    time.Duration
	hold     chan struct{}
	requests []hubRequest
}

type hubRequest struct{ host, path, auth string }

func newCDNHub(t *testing.T, files map[string][]byte) *cdnHub {
	t.Helper()
	h := &cdnHub{files: files, key: 1}
	mux := http.NewServeMux()
	mux.HandleFunc("GET hub.test/org/{name}/resolve/{commit}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		key, delay, hold := h.key, h.delay, h.hold
		h.hold = nil
		h.mu.Unlock()
		if hold != nil {
			close(hold)
			<-r.Context().Done()
			return
		}
		time.Sleep(delay)
		p := r.PathValue("path")
		b, ok := h.files[p]
		signed := fmt.Sprintf("http://cdn.test/blobs/%s?sig=secret-%d", p, key)
		switch name := r.PathValue("name"); {
		case !ok:
			http.Error(w, "Entry not found", http.StatusNotFound)
		case name == "gated" && r.Header.Get("Authorization") != "Bearer "+goodToken:
			http.Error(w, "Access to model org/gated is restricted.", http.StatusUnauthorized)
		case name == "renamed":
			http.Redirect(w, r, "/org/files/resolve/"+r.PathValue("commit")+"/"+p, http.StatusTemporaryRedirect)
		case name == "direct":
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
		case name == "badloc":
			w.Header().Set("Location", "http://cdn.test/%zz?sig=secret-1")
			w.WriteHeader(http.StatusFound)
		case name == "loop":
			http.Redirect(w, r, "http://cdn.test/loop?sig=secret-1", http.StatusFound)
		default:
			http.Redirect(w, r, signed, http.StatusFound)
		}
	})
	mux.HandleFunc("GET cdn.test/blobs/{path...}", func(w http.ResponseWriter, r *http.Request) {
		sig := r.URL.Query().Get("sig")
		h.mu.Lock()
		h.cdnReads++
		if h.expireAfter > 0 && h.cdnReads == h.expireAfter+1 {
			h.key++
		}
		valid, down := !h.refuse && sig == fmt.Sprintf("secret-%d", h.key), h.cdnDown
		h.mu.Unlock()
		if down {
			// A connection made while the CDN was up breaks too.
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		if !valid {
			// As S3 does, the refusal repeats the signature it was given.
			http.Error(w, "signature "+sig+" does not match", http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(h.files[r.PathValue("path")]))
	})
	mux.HandleFunc("GET cdn.test/loop", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.String(), http.StatusFound)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.requests = append(h.requests, hubRequest{r.Host, r.URL.Path, r.Header.Get("Authorization")})
		h.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	// Every host name reaches the test server, but cdn.test only while it is up.
	h.transport = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		h.mu.Lock()
		down := h.cdnDown && strings.HasPrefix(addr, "cdn.test:")
		h.mu.Unlock()
		if down {
			return nil, errors.New("cdn.test is down")
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}}
	t.Cleanup(h.transport.CloseIdleConnections)
	return h
}

func (h *cdnHub) client(token string) *Client {
	return &Client{HTTP: &http.Client{Transport: h.transport}, BaseURL: "http://hub.test", Token: token}
}

func (h *cdnHub) seen(host string) []hubRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []hubRequest
	for _, r := range h.requests {
		if r.host == host {
			out = append(out, r)
		}
	}
	return out
}

func (h *cdnHub) set(f func(h *cdnHub)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f(h)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{}).Read(b)
	return b
}

// ensure fetches files from src into a new store, 100,000 bytes per chunk. Ensure checks every digest.
func ensure(t *testing.T, src source.Source, files map[string][]byte, workers int) error {
	t.Helper()
	var fs []manifest.File
	for p, b := range files {
		fs = append(fs, file(t, p, b))
	}
	m, err := manifest.New(fs)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rev, _ := manifest.ParseRevisionName("files")
	return s.Ensure(t.Context(), rev, m, src, store.EnsureOptions{Workers: workers, ChunkSize: 100_000})
}

func TestSourceAsksResolveOncePerFile(t *testing.T) {
	files := map[string][]byte{"w.bin": randomBytes(1_000_000), "small.txt": []byte("small")}
	for _, tc := range []struct {
		repo           string
		hub, cdn       int
		whatHubAnswers string
	}{
		{"org/files", 2, 11, "a redirect to the CDN"},
		{"org/renamed", 4, 11, "a redirect on the hub, then one to the CDN"},
		{"org/direct", 11, 0, "the bytes"},
	} {
		hub := newCDNHub(t, files)
		// Eight readers of w.bin start at once, while the first answer is slow to come.
		hub.set(func(h *cdnHub) { h.delay = 20 * time.Millisecond })
		if err := ensure(t, hub.client(goodToken).Source(tc.repo, qwenCommit), files, 8); err != nil {
			t.Fatalf("%s: %v", tc.repo, err)
		}
		toHub, toCDN := hub.seen("hub.test"), hub.seen("cdn.test")
		if len(toHub) != tc.hub || len(toCDN) != tc.cdn {
			t.Errorf("%s answers with %s: %d requests to the hub and %d to the CDN, want %d and %d", tc.repo, tc.whatHubAnswers, len(toHub), len(toCDN), tc.hub, tc.cdn)
		}
		for _, r := range toHub {
			if r.auth != "Bearer "+goodToken {
				t.Errorf("%s: hub request %s had Authorization %q, want the token", tc.repo, r.path, r.auth)
			}
		}
		for _, r := range toCDN {
			if r.auth != "" {
				t.Errorf("%s: CDN request %s had Authorization %q, want none", tc.repo, r.path, r.auth)
			}
		}
	}
}

func TestSourceResolvesAgainWhenTheAddressExpires(t *testing.T) {
	files := map[string][]byte{"w.bin": randomBytes(1_000_000)}
	hub := newCDNHub(t, files)
	// The first eight chunks are read at once, and the last four of them find the address expired.
	hub.set(func(h *cdnHub) { h.expireAfter = 4 })
	if err := ensure(t, hub.client("").Source("org/files", qwenCommit), files, 8); err != nil {
		t.Fatal(err)
	}
	if n := len(hub.seen("hub.test")); n != 2 {
		t.Errorf("%d requests to /resolve/, want 2: the first, and one after the address expired", n)
	}
}

func TestSourceGivesUpWhenTheCDNRefusesAFreshAddress(t *testing.T) {
	w := randomBytes(1000)
	hub := newCDNHub(t, map[string][]byte{"w.bin": w})
	src := hub.client("").Source("org/files", qwenCommit)
	rc, err := src.Open(t.Context(), file(t, "w.bin", w), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	hub.set(func(h *cdnHub) { h.refuse = true })
	_, err = src.Open(t.Context(), file(t, "w.bin", w), 10, 10)
	if !errors.Is(err, source.ErrUnauthorized) {
		t.Errorf("err = %v, want ErrUnauthorized", err)
	}
	if n := len(hub.seen("hub.test")); n != 2 {
		t.Errorf("%d requests to /resolve/, want 2: the first, and one after the refusal", n)
	}
}

func TestSourceReadersOutliveTheFirstReadersContext(t *testing.T) {
	w := randomBytes(1000)
	f := file(t, "w.bin", w)
	hub := newCDNHub(t, map[string][]byte{"w.bin": w})
	src := hub.client("").Source("org/files", qwenCommit)
	arrived := make(chan struct{})
	hub.set(func(h *cdnHub) { h.hold = arrived })
	ctx, cancel := context.WithCancel(t.Context())
	firstErr := make(chan error, 1)
	go func() {
		_, err := src.Open(ctx, f, 0, 10)
		firstErr <- err
	}()
	<-arrived
	second := make(chan []byte, 1)
	go func() {
		defer close(second)
		rc, err := src.Open(t.Context(), f, 10, 10)
		if err != nil {
			t.Errorf("second reader: %v", err)
			return
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		second <- b
	}()
	// The second reader waits for the first one's answer.
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Errorf("first reader: err = %v, want context.Canceled", err)
	}
	if got := <-second; !bytes.Equal(got, w[10:20]) {
		t.Errorf("second reader got %q, want %q", got, w[10:20])
	}
	if n := len(hub.seen("hub.test")); n != 2 {
		t.Errorf("%d requests to /resolve/, want 2: the abandoned one, and the second reader's", n)
	}
}

// A source serves one token, repo and commit, so an address one source holds gives nothing to a reader of another.
func TestSourcesShareNoAddress(t *testing.T) {
	w := randomBytes(1000)
	f := file(t, "w.bin", w)
	hub := newCDNHub(t, map[string][]byte{"w.bin": w})
	read := func(c *Client, commit string) error {
		rc, err := c.Source("org/gated", commit).Open(t.Context(), f, 0, 10)
		if err == nil {
			rc.Close()
		}
		return err
	}
	if err := read(hub.client(goodToken), qwenCommit); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "hf_wrong"} {
		if err := read(hub.client(token), qwenCommit); !errors.Is(err, source.ErrUnauthorized) {
			t.Errorf("token %q: err = %v, want ErrUnauthorized from the hub", token, err)
		}
	}
	if err := read(hub.client(goodToken), llamaCommit); err != nil {
		t.Fatal(err)
	}
	if n := len(hub.seen("hub.test")); n != 4 {
		t.Errorf("%d requests to /resolve/, want 4: one per source", n)
	}
}

func TestSourceKeepsAddressesOfBoundedNumber(t *testing.T) {
	files := map[string][]byte{}
	for i := range maxAddresses + 1 {
		files[fmt.Sprintf("f%03d", i)] = []byte("ab")
	}
	hub := newCDNHub(t, files)
	src := hub.client("").Source("org/files", qwenCommit)
	read := func(p string, off int64) {
		rc, err := src.Open(t.Context(), file(t, p, files[p]), off, 1)
		if err != nil {
			t.Fatal(err)
		}
		rc.Close()
	}
	for i := range maxAddresses + 1 {
		read(fmt.Sprintf("f%03d", i), 0)
	}
	read("f000", 1)
	if n, want := len(hub.seen("hub.test")), maxAddresses+2; n != want {
		t.Errorf("%d requests to /resolve/, want %d: the address of f000 is dropped once %d others were read", n, want, maxAddresses)
	}
}

func TestErrorsNeverNameASignedAddress(t *testing.T) {
	w := randomBytes(1000)
	f := file(t, "w.bin", w)
	open := func(src source.Source, off int64) error {
		rc, err := src.Open(t.Context(), f, off, 10)
		if err == nil {
			rc.Close()
		}
		return err
	}
	for _, tc := range []struct {
		name, repo string
		run        func(*cdnHub, source.Source) error
	}{
		{"the CDN cannot be reached after the redirect", "org/files", func(h *cdnHub, src source.Source) error {
			h.set(func(h *cdnHub) { h.cdnDown = true })
			return open(src, 0)
		}},
		{"the CDN cannot be reached at a known address", "org/files", func(h *cdnHub, src source.Source) error {
			if err := open(src, 0); err != nil {
				return fmt.Errorf("first read: %w", err)
			}
			h.set(func(h *cdnHub) { h.cdnDown = true })
			return open(src, 10)
		}},
		{"the CDN's refusal repeats the signature", "org/files", func(h *cdnHub, src source.Source) error {
			h.set(func(h *cdnHub) { h.refuse = true })
			return open(src, 0)
		}},
		{"the Location does not parse", "org/badloc", func(_ *cdnHub, src source.Source) error { return open(src, 0) }},
		{"the CDN redirects forever", "org/loop", func(_ *cdnHub, src source.Source) error { return open(src, 0) }},
	} {
		hub := newCDNHub(t, map[string][]byte{"w.bin": w})
		err := tc.run(hub, hub.client(goodToken).Source(tc.repo, qwenCommit))
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: err = %v, want an error that does not name the address", tc.name, err)
		}
	}
}

func TestA429WaitsForTheQuotaWindow(t *testing.T) {
	f := file(t, "w.bin", []byte("w"))
	for _, tc := range []struct {
		headers map[string]string
		want    time.Duration
	}{
		{map[string]string{"RateLimit": `"resolvers";r=0;t=42`}, 42 * time.Second},
		{map[string]string{"Retry-After": "7"}, 7 * time.Second},
		{map[string]string{"Retry-After": "7", "RateLimit": `"resolvers";r=0;t=42`}, 42 * time.Second},
		{nil, 0},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			for k, v := range tc.headers {
				w.Header().Set(k, v)
			}
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		}))
		_, err := (&Client{HTTP: srv.Client(), BaseURL: srv.URL}).Source("org/files", qwenCommit).Open(t.Context(), f, 0, 1)
		srv.Close()
		var retry *source.RetryableError
		if !errors.As(err, &retry) || retry.After != tc.want {
			t.Errorf("429 with %v: err = %v, want RetryableError after %v", tc.headers, err, tc.want)
		}
	}
}
