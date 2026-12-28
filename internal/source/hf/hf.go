// Package hf resolves Hugging Face model revisions to manifests and serves their files by HTTP range requests.
package hf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
)

const DefaultBaseURL = "https://huggingface.co"

// Client talks to one Hugging Face endpoint with one token. Zero fields take defaults: http.DefaultClient,
// DefaultBaseURL, and no token.
type Client struct {
	HTTP    *http.Client
	BaseURL string
	Token   string
}

var (
	repoRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)?$`)
	commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type revisionInfo struct {
	SHA      string          `json:"sha"`
	Gated    json.RawMessage `json:"gated"`
	Siblings []struct {
		RFilename string `json:"rfilename"`
		BlobID    string `json:"blobId"`
		Size      *int64 `json:"size"`
		LFS       *struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"lfs"`
	} `json:"siblings"`
}

// Resolve pins revision (a branch, tag, or commit) to a commit and builds the manifest of the files matching include.
// An include pattern is a path.Match glob tried against both the full path and the base name; no patterns means
// every file. LFS files get their sha256, the rest their git blob id.
//
// The model API answers for gated repos without checking access, and the Hub serves some files of a gated repo, such
// as README.md and LICENSE, to anyone. So for a gated repo Resolve also reads the first byte of its largest LFS file,
// or of every file of the manifest when the repo has none: a nil error means this client's token can download the
// revision.
func (c *Client) Resolve(ctx context.Context, repo, revision string, include []string) (string, manifest.Manifest, error) {
	if !repoRE.MatchString(repo) {
		return "", manifest.Manifest{}, fmt.Errorf("hf: invalid repo id %q", repo)
	}
	if revision == "" {
		return "", manifest.Manifest{}, errors.New("hf: empty revision")
	}
	for _, p := range include {
		if _, err := path.Match(p, ""); err != nil {
			return "", manifest.Manifest{}, fmt.Errorf("hf: include pattern %q: %w", p, err)
		}
	}
	what := repo + "@" + revision
	resp, err := c.do(ctx, http.MethodGet, c.baseURL()+"/api/models/"+repo+"/revision/"+url.PathEscape(revision)+"?blobs=true", nil)
	if err != nil {
		return "", manifest.Manifest{}, fmt.Errorf("hf: resolve %s: %w", what, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", manifest.Manifest{}, c.statusError(resp, "resolve "+what)
	}
	var info revisionInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", manifest.Manifest{}, fmt.Errorf("hf: resolve %s: decode: %w", what, err)
	}
	if !commitRE.MatchString(info.SHA) {
		return "", manifest.Manifest{}, fmt.Errorf("hf: resolve %s: invalid commit %q", what, info.SHA)
	}
	var files []manifest.File
	var gate manifest.File
	for _, s := range info.Siblings {
		if s.LFS != nil && s.LFS.Size > gate.Size {
			gate = manifest.File{Path: s.RFilename, Size: s.LFS.Size}
		}
		if !included(s.RFilename, include) {
			continue
		}
		var (
			d    manifest.Digest
			size int64
			err  error
		)
		switch {
		case s.LFS != nil:
			d, err = manifest.NewDigest(manifest.SHA256, s.LFS.SHA256)
			size = s.LFS.Size
		case s.Size != nil:
			d, err = manifest.NewDigest(manifest.GitSHA1, s.BlobID)
			size = *s.Size
		default:
			err = errors.New("no size (was the request made without blobs=true?)")
		}
		if err == nil {
			var f manifest.File
			f, err = manifest.NewFile(s.RFilename, size, d)
			files = append(files, f)
		}
		if err != nil {
			return "", manifest.Manifest{}, fmt.Errorf("hf: resolve %s: %s: %w", what, s.RFilename, err)
		}
	}
	m, err := manifest.New(files)
	if err != nil {
		return "", manifest.Manifest{}, fmt.Errorf("hf: resolve %s: %w", what, err)
	}
	if gated(info.Gated) && m.Len() > 0 {
		check := m.Files()
		if gate.Size > 0 {
			check = []manifest.File{gate}
		}
		src := c.Source(repo, info.SHA)
		for _, f := range check {
			rc, err := src.Open(ctx, f, 0, min(f.Size, 1))
			if err != nil {
				return "", manifest.Manifest{}, err
			}
			rc.Close()
		}
	}
	return info.SHA, m, nil
}

func included(p string, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, pat := range patterns {
		if ok, _ := path.Match(pat, p); ok {
			return true
		}
		if ok, _ := path.Match(pat, path.Base(p)); ok {
			return true
		}
	}
	return false
}

// gated reports whether the API's "gated" field, false or a mode such as "auto" or "manual", restricts access.
func gated(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "false" && s != "null"
}

// Source serves the files of one commit of repo, with the token c has now.
func (c *Client) Source(repo, commit string) source.Source {
	return &revisionSource{c: *c, repo: repo, commit: commit, addrs: map[string]*address{}}
}

// maxAddresses bounds the addresses one source keeps. Past it they are all dropped, and each file still being read
// asks /resolve/ once more.
const maxAddresses = 256

// revisionSource asks /resolve/ once per file, and reads the file's other ranges from where that answer came from:
// the signed CDN address the Hub redirects to, until the CDN refuses it. An address is a bearer credential. It stays
// in memory, in a source of one token, repo and commit, and no error names it.
type revisionSource struct {
	c            Client
	repo, commit string

	mu    sync.Mutex
	addrs map[string]*address // by file path
}

// address is one /resolve/ answer, shared by the readers of a file. Its fields are set before done is closed.
type address struct {
	done chan struct{}
	// url is where the answer's bytes came from: the end of its redirects, or the /resolve/ URL itself when the origin
	// answered with the bytes.
	url string
	err error
	// abandoned says the request ended with its reader's context, so the other readers must ask again.
	abandoned bool
}

func (s *revisionSource) Open(ctx context.Context, f manifest.File, off, length int64) (io.ReadCloser, error) {
	if length == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	what := fmt.Sprintf("%s/%s [%d, +%d)", s.repo, f.Path, off, length)
	resolve := s.c.fileURL(s.repo, s.commit, f.Path)
	for retried := false; ; retried = true {
		a, lead, err := s.address(ctx, f.Path)
		if err != nil {
			return nil, err
		}
		if lead {
			r, at, err := s.c.get(ctx, resolve, off, length, what)
			s.settle(f.Path, a, at, err, err != nil && ctx.Err() != nil)
			return r, err
		}
		r, _, err := s.c.get(ctx, a.url, off, length, what)
		// The CDN refuses an expired address. The next reader asks /resolve/ for a new one, and this chunk is tried
		// once more.
		if errors.Is(err, source.ErrUnauthorized) && a.url != resolve && !retried {
			s.forget(f.Path, a)
			continue
		}
		return r, err
	}
}

// address returns the file's /resolve/ answer, once a request in flight for it has ended. With lead set there is
// none: the caller makes the request and settles a.
func (s *revisionSource) address(ctx context.Context, p string) (*address, bool, error) {
	for {
		s.mu.Lock()
		a, ok := s.addrs[p]
		if !ok {
			if len(s.addrs) >= maxAddresses {
				clear(s.addrs)
			}
			a = &address{done: make(chan struct{})}
			s.addrs[p] = a
		}
		s.mu.Unlock()
		if !ok {
			return a, true, nil
		}
		select {
		case <-a.done:
		case <-ctx.Done():
			return nil, false, context.Cause(ctx)
		}
		if !a.abandoned {
			return a, false, a.err
		}
	}
}

// settle records the lead reader's answer and wakes the readers waiting for it. A failed answer is forgotten, so the
// next reader asks again.
func (s *revisionSource) settle(p string, a *address, at string, err error, abandoned bool) {
	a.url, a.err, a.abandoned = at, err, abandoned
	if err != nil {
		s.forget(p, a)
	}
	close(a.done)
}

// forget drops a, unless another answer has taken its place.
func (s *revisionSource) forget(p string, a *address) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.addrs[p] == a {
		delete(s.addrs, p)
	}
}

// get reads [off, off+length) at u, and returns where the bytes came from after any redirects.
func (c *Client) get(ctx context.Context, u string, off, length int64, what string) (io.ReadCloser, string, error) {
	resp, err := c.do(ctx, http.MethodGet, u, http.Header{
		"Range": {fmt.Sprintf("bytes=%d-%d", off, off+length-1)},
	})
	if err != nil {
		return nil, "", fmt.Errorf("hf: get %s: %w", what, err)
	}
	switch {
	case resp.StatusCode == http.StatusPartialContent && strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", off)):
	case resp.StatusCode == http.StatusOK && off == 0:
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent:
		resp.Body.Close()
		return nil, "", fmt.Errorf("hf: get %s: server did not honor the range (status %d, Content-Range %q)", what, resp.StatusCode, resp.Header.Get("Content-Range"))
	default:
		defer resp.Body.Close()
		return nil, "", c.statusError(resp, "get "+what)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(resp.Body, length), resp.Body}, resp.Request.URL.String(), nil
}

func (c *Client) baseURL() string {
	if c.BaseURL != "" {
		return strings.TrimSuffix(c.BaseURL, "/")
	}
	return DefaultBaseURL
}

// isOrigin says whether u is on the endpoint's host and scheme.
func (c *Client) isOrigin(u *url.URL) bool {
	b, err := url.Parse(c.baseURL())
	return err == nil && strings.EqualFold(u.Host, b.Host) && u.Scheme == b.Scheme
}

func (c *Client) fileURL(repo, commit, p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return c.baseURL() + "/" + repo + "/resolve/" + commit + "/" + strings.Join(parts, "/")
}

// do sends one request, with the token only if it goes to the endpoint's host and scheme. Redirects are followed, and
// the token is dropped on one to any other: Hugging Face redirects file reads to signed CDN addresses, which need none.
func (c *Client) do(ctx context.Context, method, u string, h http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, redact(err)
	}
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "modelwarm")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	if c.Token != "" && c.isOrigin(req.URL) {
		req.Header.Set("Authorization", "Bearer "+c.Token)
		hc = tokenToOriginOnly(hc)
	}
	resp, err := hc.Do(req)
	return resp, redact(err)
}

// redact cuts the URL in an error of the HTTP client down to its scheme and host. The client names the URL it failed
// at, which after a redirect is a signed address that works for anyone who reads it.
func redact(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	u, perr := url.Parse(ue.URL)
	ue.URL = ""
	if perr == nil {
		ue.URL = u.Scheme + "://" + u.Host
	}
	// Go quotes a Location header it cannot parse.
	if strings.HasPrefix(ue.Err.Error(), "failed to parse Location header") {
		ue.Err = errors.New("failed to parse Location header")
	}
	return err
}

// tokenToOriginOnly returns a copy of hc that drops Authorization from a redirect to any host or scheme but the
// original ones, so the token never leaves for another host or goes out over plain http.
// Go's own policy keeps it for subdomains too, such as a CDN under the hub's domain.
func tokenToOriginOnly(hc *http.Client) *http.Client {
	c := *hc
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !strings.EqualFold(req.URL.Host, via[0].URL.Host) || req.URL.Scheme != via[0].URL.Scheme {
			req.Header.Del("Authorization")
		}
		if hc.CheckRedirect != nil {
			return hc.CheckRedirect(req, via)
		}
		// The default policy's limit.
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &c
}

// statusError describes an answer that is not the bytes. It quotes the origin's own message only: another host is the
// CDN behind a redirect, and its error page may repeat the signed address it was given.
func (c *Client) statusError(resp *http.Response, what string) error {
	msg := http.StatusText(resp.StatusCode) + ", from " + resp.Request.URL.Host
	if c.isOrigin(resp.Request.URL) {
		msg = resp.Header.Get("X-Error-Message")
		if msg == "" {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			msg = strings.TrimSpace(string(b))
		}
	}
	err := fmt.Errorf("hf: %s: HTTP %d: %s", what, resp.StatusCode, msg)
	switch code := resp.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return fmt.Errorf("%w: %w", source.ErrUnauthorized, err)
	case code == http.StatusNotFound:
		return fmt.Errorf("%w: %w", source.ErrNotFound, err)
	case code == http.StatusTooManyRequests:
		after := max(retryAfter(resp.Header.Get("Retry-After")), rateLimitReset(resp.Header.Get("RateLimit")))
		return &source.RetryableError{Err: err, After: after}
	case code >= 500:
		return &source.RetryableError{Err: err, After: retryAfter(resp.Header.Get("Retry-After"))}
	}
	return err
}

func retryAfter(v string) time.Duration {
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), 0)
	}
	return 0
}

// rateLimitReset reads how long the quota window has to run from a RateLimit header, in the form of the IETF draft the
// Hub follows: `"resolvers";r=0;t=120` has 0 requests left for 120 seconds. Of several limits it takes the longest.
func rateLimitReset(v string) time.Duration {
	var d time.Duration
	for limit := range strings.SplitSeq(v, ",") {
		for param := range strings.SplitSeq(limit, ";") {
			t, ok := strings.CutPrefix(strings.TrimSpace(param), "t=")
			if secs, err := strconv.Atoi(t); ok && err == nil && secs > 0 {
				d = max(d, time.Duration(secs)*time.Second)
			}
		}
	}
	return d
}
