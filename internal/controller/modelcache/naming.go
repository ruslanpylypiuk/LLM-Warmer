package modelcache

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// RevisionName is the ModelRevision name for a Hugging Face repo at one commit with one include filter.
// It hashes "repo\ncommit\n" plus the sorted, de-duplicated patterns joined by "\n", so the filter's order
// does not matter and every namespace that asks for the same content arrives at the same object. The join is
// unambiguous only because the CRD forbids line breaks in a pattern; changing the format instead would rename every
// revision in every cluster.
func RevisionName(repo, commit string, include []string) string {
	patterns := slices.Compact(slices.Sorted(slices.Values(include)))
	sum := sha256.Sum256([]byte(repo + "\n" + commit + "\n" + strings.Join(patterns, "\n")))
	return "hf-" + hex.EncodeToString(sum[:8])
}
