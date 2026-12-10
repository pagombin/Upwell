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

func TestExcludeTablesFromFilters(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "[exclude-table]\ncron.job\ncron.job_run_details\n"},
		{"[exclude-schema]\naudit\n", "[exclude-schema]\naudit\n[exclude-table]\ncron.job\ncron.job_run_details\n"},
		{"[exclude-table]\npublic.big\n", "[exclude-table]\ncron.job\ncron.job_run_details\npublic.big\n"},
		// include-only-table already leaves them out, and pgcopydb refuses
		// it together with exclude-table.
		{"[include-only-table]\npublic.a\n", "[include-only-table]\npublic.a\n"},
	}
	for _, c := range cases {
		if got := ExcludeTables(c.in, []string{"cron.job", "cron.job_run_details"}); got != c.want {
			t.Errorf("ExcludeTables(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := ExcludeTables("[exclude-schema]\na\n", nil); got != "[exclude-schema]\na\n" {
		t.Errorf("no tables: %q", got)
	}
}
