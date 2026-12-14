package v1alpha1

import (
	"strings"
	"testing"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const (
	weightsDigest = "sha256:5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03"
	configDigest  = "gitsha1:ce013625030ba8dba906f756967f9e9ca394464a"
)

// specWithDigest returns a spec whose files are listed out of path order and whose manifestDigest is computed independently
// from the same entries, so Manifest must sort before hashing to agree with it.
func specWithDigest(t *testing.T) ModelRevisionSpec {
	t.Helper()
	files := []RevisionFile{
		{Path: "model.safetensors", Size: 6, Digest: weightsDigest},
		{Path: "config.json", Size: 6, Digest: configDigest},
	}
	var mfs []manifest.File
	for _, f := range files {
		d, err := manifest.ParseDigest(f.Digest)
		if err != nil {
			t.Fatal(err)
		}
		mfs = append(mfs, manifest.File{Path: f.Path, Size: f.Size, Digest: d})
	}
	m, err := manifest.New(mfs)
	if err != nil {
		t.Fatal(err)
	}
	return ModelRevisionSpec{
		Source:         RevisionSource{HuggingFace: &HuggingFaceCommit{Repo: "Qwen/Qwen2.5-0.5B", Commit: strings.Repeat("a", 40)}},
		Files:          files,
		ManifestDigest: m.Digest().String(),
	}
}

func TestManifestParsesMatchingSpec(t *testing.T) {
	spec := specWithDigest(t)
	m, err := spec.Manifest()
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if m.Digest().String() != spec.ManifestDigest {
		t.Errorf("digest = %v, want %v", m.Digest(), spec.ManifestDigest)
	}
	if m.Len() != 2 || m.Size() != 12 {
		t.Errorf("got %d files of %d bytes, want 2 files of 12 bytes", m.Len(), m.Size())
	}
	if first := m.Files()[0].Path; first != "config.json" {
		t.Errorf("first file = %q, want config.json (path order)", first)
	}
}

func TestManifestRejects(t *testing.T) {
	for name, mutate := range map[string]func(*ModelRevisionSpec){
		"digest mismatch":          func(s *ModelRevisionSpec) { s.Files[0].Size++ },
		"wrong manifestDigest":     func(s *ModelRevisionSpec) { s.ManifestDigest = weightsDigest },
		"bad manifestDigest":       func(s *ModelRevisionSpec) { s.ManifestDigest = "sha256:xyz" },
		"bad file digest":          func(s *ModelRevisionSpec) { s.Files[1].Digest = "md5:abc" },
		"path escapes revision":    func(s *ModelRevisionSpec) { s.Files[0].Path = "../model.safetensors" },
		"duplicate path":           func(s *ModelRevisionSpec) { s.Files[1].Path = s.Files[0].Path },
		"reserved completion name": func(s *ModelRevisionSpec) { s.Files[0].Path = manifest.ReservedPrefix },
	} {
		t.Run(name, func(t *testing.T) {
			spec := specWithDigest(t)
			mutate(&spec)
			if _, err := spec.Manifest(); err == nil {
				t.Fatal("Manifest succeeded, want error")
			}
		})
	}
}
