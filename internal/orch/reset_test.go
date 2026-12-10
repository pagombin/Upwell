package orch

import "testing"

// Anco (mvj4bs, 2026-12-10): Run again tried to drop the target's defaultdb,
// which held only what came from the source. defaultdb is the platform's
// own database and the one Upwell's target connection opens, so it must be
// reset object by object, never dropped (D152).
func TestResetNeverDropsPlatformDatabases(t *testing.T) {
	for _, tc := range []struct {
		target, maint string
		drop          bool
	}{
		{"defaultdb", "defaultdb", false},
		{"defaultdb", "postgres", false},
		{"DefaultDB", "postgres", true}, // a different (quoted) name is an ordinary database
		{"postgres", "defaultdb", false},
		{"template1", "defaultdb", false},
		{"template0", "defaultdb", false},
		{"_dodb", "defaultdb", false},
		{"appdb", "appdb", false}, // the connection's own database
		{"appdb", "defaultdb", true},
		{"bluebarrydb", "defaultdb", true},
	} {
		if got := mayDropTargetDatabase(tc.target, tc.maint); got != tc.drop {
			t.Errorf("mayDropTargetDatabase(%q, %q) = %v, want %v", tc.target, tc.maint, got, tc.drop)
		}
	}
}
