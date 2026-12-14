package modelcache

import (
	"testing"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const qwen = "Qwen/Qwen2.5-0.5B"
const qwenCommit = "060db6499f32faf8b98477b0a26969ef7d8b9987"

func TestRevisionName(t *testing.T) {
	// The golden values were computed outside Go (Python hashlib) from the documented formula. Changing them
	// renames every revision in every cluster.
	for _, tc := range []struct {
		name    string
		include []string
		want    string
	}{
		{"golden", []string{"*.json", "*.safetensors", "*.txt"}, "hf-a77369b4fff58a82"},
		{"order does not matter", []string{"*.txt", "*.json", "*.safetensors"}, "hf-a77369b4fff58a82"},
		{"duplicates do not matter", []string{"*.json", "*.txt", "*.safetensors", "*.json"}, "hf-a77369b4fff58a82"},
		{"no filter", nil, "hf-61857e5ea5892373"},
		{"empty filter is no filter", []string{}, "hf-61857e5ea5892373"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RevisionName(qwen, qwenCommit, tc.include)
			if got != tc.want {
				t.Errorf("RevisionName = %s, want %s", got, tc.want)
			}
			if _, err := manifest.ParseRevisionName(got); err != nil {
				t.Errorf("not a valid revision name: %v", err)
			}
		})
	}
	base := RevisionName(qwen, qwenCommit, []string{"*.json"})
	for name, other := range map[string]string{
		"repo":    RevisionName("Qwen/Qwen2.5-7B", qwenCommit, []string{"*.json"}),
		"commit":  RevisionName(qwen, "1111111111111111111111111111111111111111", []string{"*.json"}),
		"include": RevisionName(qwen, qwenCommit, []string{"*.json", "*.txt"}),
	} {
		if other == base {
			t.Errorf("a different %s gave the same name %s", name, base)
		}
	}
}
