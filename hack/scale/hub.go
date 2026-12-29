package main

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sync/atomic"
	"time"
)

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

type hubSibling struct {
	RFilename string  `json:"rfilename"`
	BlobID    string  `json:"blobId"`
	Size      *int64  `json:"size,omitempty"`
	LFS       *hubLFS `json:"lfs,omitempty"`
}

type hubLFS struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func sha1Hex(s string) string {
	b := sha1.Sum([]byte(s))
	return hex.EncodeToString(b[:])
}

// hubRevision is the model API's answer for any repo and revision. The commit is derived from both, and a revision that
// is already a commit is its own, so a cache that resolved once resolves to the same commit when its pin is checked
// again. Each revision has a config.json and one LFS weights file of size bytes.
func hubRevision(repo, rev string, size int64) map[string]any {
	commit := rev
	if !commitRE.MatchString(rev) {
		commit = sha1Hex(repo + "@" + rev)
	}
	two := int64(2)
	weights := sha256.Sum256([]byte(commit + "/model.safetensors"))
	return map[string]any{
		"sha":   commit,
		"gated": false,
		"siblings": []hubSibling{
			{RFilename: "config.json", BlobID: sha1Hex(commit + "/config.json"), Size: &two},
			{RFilename: "model.safetensors", BlobID: sha1Hex(commit + "/model.safetensors"), LFS: &hubLFS{SHA256: hex.EncodeToString(weights[:]), Size: size}},
		},
	}
}

// hubMain serves GET /api/models/<owner>/<name>/revision/<rev>, the one call the controller's resolver makes, and
// GET /calls, how many it answered. It serves no file, as no agent runs.
func hubMain(args []string) error {
	fs := flag.NewFlagSet("hub", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "listen address")
	size := fs.Int64("bytes", 15_000_000_000, "size of each revision's weights file")
	fs.Parse(args)
	var calls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/models/{owner}/{name}/revision/{rev}", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		repo := r.PathValue("owner") + "/" + r.PathValue("name")
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(hubRevision(repo, r.PathValue("rev"), *size)); err != nil {
			slog.Error("write answer", "err", err)
		}
	})
	mux.HandleFunc("GET /calls", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, calls.Load())
	})
	slog.Info("fake hub listening", "addr", *addr, "bytes", *size)
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}
