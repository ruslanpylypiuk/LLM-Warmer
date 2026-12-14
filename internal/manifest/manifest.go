package manifest

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
)

// File is one entry of a Manifest. Path is slash-separated and relative to the revision root.
type File struct {
	Path   string
	Size   int64
	Digest Digest
}

// ReservedPrefix starts the names a store keeps at the root of a revision directory, so no manifest path may start with it.
const ReservedPrefix = ".complete"

func NewFile(path string, size int64, d Digest) (File, error) {
	f := File{Path: path, Size: size, Digest: d}
	return f, f.validate()
}

func (f File) validate() error {
	switch {
	case !fs.ValidPath(f.Path) || f.Path == ".":
		return fmt.Errorf("manifest: path %q must be relative, clean, and free of '..'", f.Path)
	case strings.ContainsAny(f.Path, "\x00\n\r\\"):
		return fmt.Errorf("manifest: path %q contains a NUL, newline, or backslash", f.Path)
	case strings.HasPrefix(f.Path, ReservedPrefix):
		return fmt.Errorf("manifest: path %q starts with the reserved name %q", f.Path, ReservedPrefix)
	case f.Size < 0:
		return fmt.Errorf("manifest: %s has negative size %d", f.Path, f.Size)
	case f.Digest.IsZero():
		return fmt.Errorf("manifest: %s has no digest", f.Path)
	}
	return nil
}

// Manifest is the validated, path-sorted file list of one revision. The zero Manifest is valid and empty.
type Manifest struct {
	files []File
}

func New(files []File) (Manifest, error) {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b File) int { return cmp.Compare(a.Path, b.Path) })
	for i, f := range sorted {
		if err := f.validate(); err != nil {
			return Manifest{}, err
		}
		if i > 0 && sorted[i-1].Path == f.Path {
			return Manifest{}, fmt.Errorf("manifest: duplicate path %q", f.Path)
		}
	}
	if err := checkPrefixConflicts(sorted); err != nil {
		return Manifest{}, err
	}
	return Manifest{files: sorted}, nil
}

// checkPrefixConflicts rejects a path that is also used as a directory, such as "a" and "a/b".
func checkPrefixConflicts(sorted []File) error {
	paths := make(map[string]bool, len(sorted))
	for _, f := range sorted {
		paths[f.Path] = true
	}
	for _, f := range sorted {
		for dir := f.Path; ; {
			i := strings.LastIndexByte(dir, '/')
			if i < 0 {
				break
			}
			dir = dir[:i]
			if paths[dir] {
				return fmt.Errorf("manifest: %q is both a file and the directory of %q", dir, f.Path)
			}
		}
	}
	return nil
}

// Files returns a copy of the entries, sorted by path.
func (m Manifest) Files() []File { return slices.Clone(m.files) }

func (m Manifest) Len() int { return len(m.files) }

func (m Manifest) Size() int64 {
	var n int64
	for _, f := range m.files {
		n += f.Size
	}
	return n
}

// Digest identifies the manifest's content. It is sha256 over one line per file, in path order:
// "<digest> <size> <path>\n". Stores record it in the completion marker, so this encoding must never change.
func (m Manifest) Digest() Digest {
	h := SHA256.NewHasher(0)
	for _, f := range m.files {
		fmt.Fprintf(h, "%s %d %s\n", f.Digest, f.Size, f.Path)
	}
	return h.Digest()
}

// RevisionName names a revision directory in a node store. It is a DNS label, so it is also safe as a path element.
// The zero RevisionName is invalid and is never produced by ParseRevisionName.
type RevisionName struct {
	name string
}

var revisionNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

var ErrInvalidRevisionName = errors.New("manifest: invalid revision name")

func ParseRevisionName(s string) (RevisionName, error) {
	if !revisionNameRE.MatchString(s) {
		return RevisionName{}, fmt.Errorf("%w %q: want a DNS label of at most 63 characters", ErrInvalidRevisionName, s)
	}
	return RevisionName{name: s}, nil
}

func (r RevisionName) String() string { return r.name }
func (r RevisionName) IsZero() bool   { return r.name == "" }
