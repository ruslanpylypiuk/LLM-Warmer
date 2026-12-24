// Command storefetch resolves a Hugging Face revision and fetches it into a node store, to check the store against
// the real hub. It reads a token from HF_TOKEN if set.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

func main() {
	repo := flag.String("repo", "", "Hugging Face repo id, such as Qwen/Qwen2.5-0.5B")
	revision := flag.String("revision", "main", "branch, tag, or commit")
	include := flag.String("include", "", "comma-separated globs; empty fetches every file")
	root := flag.String("root", "", "store root directory")
	workers := flag.Int("workers", store.DefaultWorkers, "concurrent range reads")
	chunk := flag.Int64("chunk-size", store.DefaultChunkSize, "bytes per range read")
	warm := flag.Bool("warm", false, "read the revision into the page cache after fetching it")
	flag.Parse()
	if *repo == "" || *root == "" {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *repo, *revision, splitList(*include), *root, *workers, *chunk, *warm); err != nil {
		fmt.Fprintln(os.Stderr, "storefetch:", err)
		os.Exit(1)
	}
}

func splitList(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func run(ctx context.Context, repo, revision string, include []string, root string, workers int, chunk int64, warm bool) error {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = workers
	hub := &hubCounter{rt: transport}
	client := &hf.Client{HTTP: &http.Client{Transport: hub}, Token: os.Getenv("HF_TOKEN")}

	commit, m, err := client.Resolve(ctx, repo, revision, include)
	if err != nil {
		return err
	}
	name, err := revisionName(repo, commit, include)
	if err != nil {
		return err
	}
	s, err := store.Open(root)
	if err != nil {
		return err
	}
	defer s.Close()

	src := &countingSource{src: client.Source(repo, commit)}
	lastTenth := int64(-1)
	start := time.Now()
	err = s.Ensure(ctx, name, m, src, store.EnsureOptions{
		Workers:   workers,
		ChunkSize: chunk,
		Progress: func(done, total int64) {
			if tenth := done * 10 / max(total, 1); tenth != lastTenth {
				lastTenth = tenth
				fmt.Fprintf(os.Stderr, "%3d%%  %d / %d bytes  %.1fs\n", tenth*10, done, total, time.Since(start).Seconds())
			}
		},
	})
	secs := time.Since(start).Seconds()
	if err != nil {
		return err
	}
	path, err := s.Path(name)
	if err != nil {
		return err
	}
	resident, total, err := s.Resident(name)
	if err != nil {
		return err
	}
	fetched := src.bytes.Load()
	if warm {
		warmStart := time.Now()
		n, err := store.Warm(ctx, path, 4)
		if err != nil {
			return err
		}
		before := resident
		if resident, total, err = s.Resident(name); err != nil {
			return err
		}
		fmt.Printf("warm           read %d bytes in %.2f s; resident %d -> %d of %d bytes\n", n, time.Since(warmStart).Seconds(), before, resident, total)
	}
	fmt.Printf("commit         %s\n", commit)
	fmt.Printf("revision       %s\n", name)
	fmt.Printf("path           %s\n", path)
	fmt.Printf("manifest       %s, %d files, %d bytes\n", m.Digest(), m.Len(), m.Size())
	fmt.Printf("source reads   %d requests, %d bytes\n", src.reads.Load(), fetched)
	fmt.Printf("hub requests   %d to /resolve/, %d to the API, %d to other hosts such as the CDN\n", hub.resolves.Load(), hub.api.Load(), hub.elsewhere.Load())
	fmt.Printf("ensure         %.2f s, %.1f MB/s fetched (wall time includes verification)\n", secs, float64(fetched)/1e6/secs)
	fmt.Printf("resident       %d of %d bytes in page cache\n", resident, total)
	for _, f := range m.Files() {
		fmt.Printf("  %s %12d %s\n", f.Digest, f.Size, f.Path)
	}
	return nil
}

// revisionName derives a stable store name from what identifies the bytes: repo, commit, and file filter.
func revisionName(repo, commit string, include []string) (manifest.RevisionName, error) {
	include = slices.Sorted(slices.Values(include))
	sum := sha256.Sum256([]byte(repo + "\x00" + commit + "\x00" + strings.Join(include, ",")))
	return manifest.ParseRevisionName("hf-" + hex.EncodeToString(sum[:])[:16])
}

// hubCounter counts the HTTP requests that go to the Hub's /resolve/, which its quota counts, to its API, and to other
// hosts.
type hubCounter struct {
	rt                       http.RoundTripper
	resolves, api, elsewhere atomic.Int64
}

func (h *hubCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	switch {
	case req.URL.Host != strings.TrimPrefix(hf.DefaultBaseURL, "https://"):
		h.elsewhere.Add(1)
	case strings.Contains(req.URL.Path, "/resolve/"):
		h.resolves.Add(1)
	default:
		h.api.Add(1)
	}
	return h.rt.RoundTrip(req)
}

type countingSource struct {
	src   source.Source
	reads atomic.Int64
	bytes atomic.Int64
}

func (c *countingSource) Open(ctx context.Context, f manifest.File, off, n int64) (io.ReadCloser, error) {
	c.reads.Add(1)
	rc, err := c.src.Open(ctx, f, off, n)
	if err != nil {
		return nil, err
	}
	return countingReader{rc, &c.bytes}, nil
}

type countingReader struct {
	io.ReadCloser
	n *atomic.Int64
}

func (r countingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.n.Add(int64(n))
	return n, err
}
