// Package manifest defines the identity of model files: content digests, file entries, the manifest of a revision, and revision names.
package manifest

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"strconv"
	"strings"
)

type Alg uint8

const (
	SHA256 Alg = iota + 1
	// GitSHA1 is git's blob id: sha1("blob <size>\x00" + content). Hugging Face uses it for files not stored in LFS.
	GitSHA1
)

func (a Alg) String() string {
	switch a {
	case SHA256:
		return "sha256"
	case GitSHA1:
		return "gitsha1"
	}
	return "Alg(" + strconv.Itoa(int(a)) + ")"
}

func (a Alg) hexLen() int {
	switch a {
	case SHA256:
		return 2 * sha256.Size
	case GitSHA1:
		return 2 * sha1.Size
	}
	return 0
}

func parseAlg(s string) (Alg, bool) {
	switch s {
	case "sha256":
		return SHA256, true
	case "gitsha1":
		return GitSHA1, true
	}
	return 0, false
}

// Digest is a content hash tagged with its algorithm, so digests of different algorithms never compare equal.
// The zero Digest is invalid and is never produced by the constructors.
type Digest struct {
	alg Alg
	hex string
}

func NewDigest(alg Alg, hexStr string) (Digest, error) {
	n := alg.hexLen()
	if n == 0 {
		return Digest{}, fmt.Errorf("manifest: unknown digest algorithm %v", alg)
	}
	if len(hexStr) != n {
		return Digest{}, fmt.Errorf("manifest: %v digest needs %d hex characters, got %d", alg, n, len(hexStr))
	}
	for _, c := range []byte(hexStr) {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return Digest{}, fmt.Errorf("manifest: %v digest %q is not lowercase hex", alg, hexStr)
		}
	}
	return Digest{alg: alg, hex: hexStr}, nil
}

// ParseDigest parses "sha256:<64 hex>" or "gitsha1:<40 hex>".
func ParseDigest(s string) (Digest, error) {
	algStr, hexStr, ok := strings.Cut(s, ":")
	if !ok {
		return Digest{}, fmt.Errorf("manifest: digest %q has no algorithm prefix", s)
	}
	alg, ok := parseAlg(algStr)
	if !ok {
		return Digest{}, fmt.Errorf("manifest: digest %q has unknown algorithm %q", s, algStr)
	}
	return NewDigest(alg, hexStr)
}

func (d Digest) Alg() Alg       { return d.alg }
func (d Digest) Hex() string    { return d.hex }
func (d Digest) IsZero() bool   { return d.alg == 0 }
func (d Digest) String() string { return d.alg.String() + ":" + d.hex }

// Hasher computes a Digest of one algorithm.
type Hasher struct {
	hash.Hash
	alg Alg
}

// NewHasher returns a Hasher for content of the given size. The size is part of a git blob id, so it must match the bytes written.
func (a Alg) NewHasher(size int64) *Hasher {
	switch a {
	case SHA256:
		return &Hasher{Hash: sha256.New(), alg: a}
	case GitSHA1:
		h := sha1.New()
		fmt.Fprintf(h, "blob %d\x00", size)
		return &Hasher{Hash: h, alg: a}
	}
	panic(fmt.Sprintf("manifest: NewHasher on unknown algorithm %v", a))
}

func (h *Hasher) Digest() Digest {
	return Digest{alg: h.alg, hex: hex.EncodeToString(h.Sum(nil))}
}
