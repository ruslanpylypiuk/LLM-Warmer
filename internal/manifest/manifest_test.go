package manifest

import (
	"errors"
	"strings"
	"testing"
)

const (
	helloSHA256  = "5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03"
	helloGitSHA1 = "ce013625030ba8dba906f756967f9e9ca394464a" // git hash-object of "hello\n"
)

func mustDigest(t *testing.T, s string) Digest {
	t.Helper()
	d, err := ParseDigest(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestParseDigest(t *testing.T) {
	for _, s := range []string{"sha256:" + helloSHA256, "gitsha1:" + helloGitSHA1} {
		d, err := ParseDigest(s)
		if err != nil {
			t.Fatalf("ParseDigest(%q): %v", s, err)
		}
		if d.String() != s {
			t.Errorf("String() = %q, want %q", d.String(), s)
		}
	}
	for _, s := range []string{
		"",
		helloSHA256,
		"md5:" + helloSHA256,
		"sha256:" + helloGitSHA1,
		"gitsha1:" + helloSHA256,
		"sha256:" + strings.ToUpper(helloSHA256),
		"sha256:" + helloSHA256[:63] + "g",
	} {
		if _, err := ParseDigest(s); err == nil {
			t.Errorf("ParseDigest(%q) succeeded, want error", s)
		}
	}
}

func TestHasherYieldsKnownDigests(t *testing.T) {
	for _, want := range []string{"sha256:" + helloSHA256, "gitsha1:" + helloGitSHA1} {
		d := mustDigest(t, want)
		h := d.Alg().NewHasher(6)
		h.Write([]byte("hello\n"))
		if got := h.Digest(); got != d {
			t.Errorf("%v hasher = %v, want %v", d.Alg(), got, d)
		}
	}
	if SHA256.NewHasher(0).Digest() == GitSHA1.NewHasher(0).Digest() {
		t.Error("digests of different algorithms compare equal")
	}
}

func TestNewFileValidatesPath(t *testing.T) {
	d := mustDigest(t, "sha256:"+helloSHA256)
	for _, p := range []string{"config.json", "a/b/c.safetensors", "a/.complete", "with space.txt", ".gitattributes"} {
		if _, err := NewFile(p, 1, d); err != nil {
			t.Errorf("NewFile(%q): %v", p, err)
		}
	}
	for _, p := range []string{"", ".", "/abs", "../up", "a/../b", "a//b", "./a", "a/", "a/./b", ".complete", ".complete/x", ".complete.tmp", "a\nb", "a\x00b", `a\b`} {
		if _, err := NewFile(p, 1, d); err == nil {
			t.Errorf("NewFile(%q) succeeded, want error", p)
		}
	}
	if _, err := NewFile("a", -1, d); err == nil {
		t.Error("negative size accepted")
	}
	if _, err := NewFile("a", 1, Digest{}); err == nil {
		t.Error("zero digest accepted")
	}
}

func TestNewSortsAndRejectsConflicts(t *testing.T) {
	d := mustDigest(t, "sha256:"+helloSHA256)
	m, err := New([]File{{Path: "b", Size: 1, Digest: d}, {Path: "a/x", Size: 2, Digest: d}})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Files(); got[0].Path != "a/x" || got[1].Path != "b" {
		t.Errorf("Files() not sorted: %+v", got)
	}
	if m.Size() != 3 {
		t.Errorf("Size() = %d, want 3", m.Size())
	}
	for name, files := range map[string][]File{
		"duplicate":    {{Path: "a", Size: 1, Digest: d}, {Path: "a", Size: 1, Digest: d}},
		"file and dir": {{Path: "a", Size: 1, Digest: d}, {Path: "a/b", Size: 1, Digest: d}},
		"invalid path": {{Path: "../a", Size: 1, Digest: d}},
	} {
		if _, err := New(files); err == nil {
			t.Errorf("%s: New succeeded, want error", name)
		}
	}
}

func TestManifestDigestIsCanonical(t *testing.T) {
	a := mustDigest(t, "sha256:"+helloSHA256)
	b := mustDigest(t, "gitsha1:"+helloGitSHA1)
	files := []File{{Path: "x", Size: 6, Digest: a}, {Path: "y", Size: 6, Digest: b}}
	m1, _ := New(files)
	m2, _ := New([]File{files[1], files[0]})
	if m1.Digest() != m2.Digest() {
		t.Error("digest depends on input order")
	}
	m3, _ := New([]File{{Path: "x", Size: 7, Digest: a}, files[1]})
	if m1.Digest() == m3.Digest() {
		t.Error("digest ignores size")
	}
	// Pins the encoding: changing it would change every stored revision's identity.
	if got, want := m1.Digest().String(), "sha256:"+sha256Hex("sha256:"+helloSHA256+" 6 x\ngitsha1:"+helloGitSHA1+" 6 y\n"); got != want {
		t.Errorf("Digest() = %s, want %s", got, want)
	}
}

func sha256Hex(s string) string {
	h := SHA256.NewHasher(0)
	h.Write([]byte(s))
	return h.Digest().Hex()
}

func TestParseRevisionName(t *testing.T) {
	for _, s := range []string{"a", "hf-3f9a1c7d2e44b0a1", strings.Repeat("a", 63)} {
		r, err := ParseRevisionName(s)
		if err != nil || r.String() != s {
			t.Errorf("ParseRevisionName(%q) = %v, %v", s, r, err)
		}
	}
	for _, s := range []string{"", "-a", "a-", "A", "a_b", "a/b", "..", strings.Repeat("a", 64)} {
		if _, err := ParseRevisionName(s); !errors.Is(err, ErrInvalidRevisionName) {
			t.Errorf("ParseRevisionName(%q) err = %v, want ErrInvalidRevisionName", s, err)
		}
	}
}
