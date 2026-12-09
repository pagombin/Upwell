package pgpack

import "testing"

// D122: only upwell.14 and later drop a left-out table's changes under
// test_decoding; older builds apply them on the target.
func TestEngineFiltersChanges(t *testing.T) {
	for v, want := range map[string]bool{"0.18+upwell.13": false, "0.18+upwell.14": true, "0.18+upwell.15": true, "0.18": false, "0.18-1.pgdg24.04+1": false} {
		if got := EngineFiltersChanges(v); got != want {
			t.Errorf("%s: %v, want %v", v, got, want)
		}
	}
}
