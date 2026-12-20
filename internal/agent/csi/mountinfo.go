package csi

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// mountEntry is one line of /proc/self/mountinfo.
type mountEntry struct {
	// dev is the major:minor of the mounted filesystem.
	dev string
	// root is the mounted directory as a path inside that filesystem, so a bind mount shows its source here.
	root       string
	mountPoint string
	readOnly   bool
	// source is the device or name the filesystem was mounted from, such as /dev/loop3.
	source string
}

// isCompileVolume reports whether e is a compile cache volume: the root of a filesystem on a loop device. A model
// volume is a bind of a directory of the store, so its root is never "/".
func (e mountEntry) isCompileVolume() bool {
	return e.root == "/" && strings.HasPrefix(e.source, "/dev/loop")
}

// mountTable is the mount table in mountinfo order, so a later entry at a mount point is mounted over an earlier one.
type mountTable []mountEntry

// parseMountInfo reads the format of proc(5):
//
//	36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw,errors=continue
func parseMountInfo(b []byte) (mountTable, error) {
	var t mountTable
	for i, line := range strings.Split(string(b), "\n") {
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 10 {
			return nil, fmt.Errorf("mountinfo line %d: %d fields, want at least 10", i+1, len(f))
		}
		root, err := unescapeOctal(f[3])
		if err != nil {
			return nil, fmt.Errorf("mountinfo line %d: %w", i+1, err)
		}
		mp, err := unescapeOctal(f[4])
		if err != nil {
			return nil, fmt.Errorf("mountinfo line %d: %w", i+1, err)
		}
		ro := false
		for _, o := range strings.Split(f[5], ",") {
			ro = ro || o == "ro"
		}
		// Optional fields come between the mount options and a lone "-", then the type and the source.
		sep := slices.Index(f[6:], "-") + 6
		if sep < 6 || sep+2 >= len(f) {
			return nil, fmt.Errorf("mountinfo line %d: no filesystem type and source after the optional fields", i+1)
		}
		src, err := unescapeOctal(f[sep+2])
		if err != nil {
			return nil, fmt.Errorf("mountinfo line %d: %w", i+1, err)
		}
		t = append(t, mountEntry{dev: f[2], root: root, mountPoint: mp, readOnly: ro, source: src})
	}
	return t, nil
}

// unescapeOctal undoes the kernel's \NNN escaping of space, tab, newline and backslash in mountinfo paths.
func unescapeOctal(s string) (string, error) {
	if !strings.Contains(s, `\`) {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+4 > len(s) {
			return "", fmt.Errorf("bad escape in %q", s)
		}
		n, err := strconv.ParseUint(s[i+1:i+4], 8, 8)
		if err != nil {
			return "", fmt.Errorf("bad escape in %q", s)
		}
		b.WriteByte(byte(n))
		i += 3
	}
	return b.String(), nil
}

// at returns the topmost mount at mountPoint.
func (t mountTable) at(mountPoint string) (mountEntry, bool) {
	for i := len(t) - 1; i >= 0; i-- {
		if t[i].mountPoint == mountPoint {
			return t[i], true
		}
	}
	return mountEntry{}, false
}

// locate returns the filesystem dir lives on and its path inside that filesystem, which is what a bind mount of dir
// reports as its root.
func (t mountTable) locate(dir string) (dev, root string, ok bool) {
	dir = path.Clean(dir)
	best := -1
	for i, e := range t {
		if !within(dir, e.mountPoint) {
			continue
		}
		if best < 0 || len(e.mountPoint) >= len(t[best].mountPoint) {
			best = i
		}
	}
	if best < 0 {
		return "", "", false
	}
	e := t[best]
	return e.dev, path.Join(e.root, strings.TrimPrefix(dir, e.mountPoint)), true
}

// inUse counts, for each revision of the store at storeDir, the pods under podsDir that mount it.
func (t mountTable) inUse(storeDir, podsDir string) map[manifest.RevisionName]int32 {
	out := map[manifest.RevisionName]int32{}
	dev, revisions, ok := t.locate(path.Join(storeDir, "revisions"))
	if !ok {
		return out
	}
	pods := map[manifest.RevisionName]map[string]bool{}
	for _, e := range t {
		name, ok := strings.CutPrefix(e.root, revisions+"/")
		if e.dev != dev || !ok {
			continue
		}
		rev, err := manifest.ParseRevisionName(name)
		if err != nil {
			continue
		}
		rel, ok := strings.CutPrefix(e.mountPoint, path.Clean(podsDir)+"/")
		if !ok {
			continue
		}
		uid, _, _ := strings.Cut(rel, "/")
		if pods[rev] == nil {
			pods[rev] = map[string]bool{}
		}
		if !pods[rev][uid] {
			pods[rev][uid] = true
			out[rev]++
		}
	}
	return out
}

// within reports whether p is dir or below it.
func within(p, dir string) bool {
	return dir == "/" || p == dir || strings.HasPrefix(p, dir+"/")
}
