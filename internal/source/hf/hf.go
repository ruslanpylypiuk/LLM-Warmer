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
		return "", manifest.Manifest{}, statusError(resp, "resolve "+what)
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

// Source serves the files of one commit of repo.
func (c *Client) Source(repo, commit string) source.Source {
	return revisionSource{c: c, repo: repo, commit: commit}
}

type revisionSource struct {
	c            *Client
	repo, commit string
}

func (s revisionSource) Open(ctx context.Context, f manifest.File, off, length int64) (io.ReadCloser, error) {
	if length == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	what := fmt.Sprintf("%s/%s [%d, +%d)", s.repo, f.Path, off, length)
	resp, err := s.c.do(ctx, http.MethodGet, s.c.fileURL(s.repo, s.commit, f.Path), http.Header{
		"Range": {fmt.Sprintf("bytes=%d-%d", off, off+length-1)},
	})
	if err != nil {
		return nil, fmt.Errorf("hf: get %s: %w", what, err)
	}
	switch {
	case resp.StatusCode == http.StatusPartialContent && strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", off)):
	case resp.StatusCode == http.StatusOK && off == 0:
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent:
		resp.Body.Close()
		return nil, fmt.Errorf("hf: get %s: server did not honor the range (status %d, Content-Range %q)", what, resp.StatusCode, resp.Header.Get("Content-Range"))
	default:
		defer resp.Body.Close()
		return nil, statusError(resp, "get "+what)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(resp.Body, length), resp.Body}, nil
}

func (c *Client) baseURL() string {
	if c.BaseURL != "" {
		return strings.TrimSuffix(c.BaseURL, "/")
	}
	return DefaultBaseURL
}

func (c *Client) fileURL(repo, commit, p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return c.baseURL() + "/" + repo + "/resolve/" + commit + "/" + strings.Join(parts, "/")
}

// do sends one request. Redirects are followed, and the token is sent only to the host the request was made to:
// Hugging Face redirects file reads to signed CDN URLs, which need none.
func (c *Client) do(ctx context.Context, method, u string, h http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "modelwarm")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
		hc = tokenToOriginOnly(hc)
	}
	return hc.Do(req)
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

func statusError(resp *http.Response, what string) error {
	msg := resp.Header.Get("X-Error-Message")
	if msg == "" {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg = strings.TrimSpace(string(b))
	}
	err := fmt.Errorf("hf: %s: HTTP %d: %s", what, resp.StatusCode, msg)
	switch code := resp.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return fmt.Errorf("%w: %w", source.ErrUnauthorized, err)
	case code == http.StatusNotFound:
		return fmt.Errorf("%w: %w", source.ErrNotFound, err)
	case code == http.StatusTooManyRequests || code >= 500:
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
