package pgpack

import (
	"os"
	"path/filepath"
	"testing"
)

func fakeClient(t *testing.T, root string, major string) {
	d := filepath.Join(root, major, "bin")
	os.MkdirAll(d, 0o755)
	for _, tool := range []string{"pg_config", "psql", "pg_dump", "pg_dumpall", "pg_restore"} {
		os.WriteFile(filepath.Join(d, tool), nil, 0o755)
	}
}

// D120: the engine must use the source's own client version when it is
// installed, not the newest one on the PATH.
func TestClientDirFor(t *testing.T) {
	root := t.TempDir()
	old := ClientRoot
	ClientRoot = root
	defer func() { ClientRoot = old }()
	fakeClient(t, root, "16")
	fakeClient(t, root, "18")
	os.MkdirAll(filepath.Join(root, "17", "bin"), 0o755) // incomplete: no tools
	cases := []struct {
		src, want int
		ok        bool
	}{{16, 16, true}, {17, 18, true}, {15, 16, true}, {18, 18, true}, {19, 0, false}}
	for _, c := range cases {
		_, got, ok := ClientDirFor(c.src)
		if got != c.want || ok != c.ok {
			t.Errorf("source %d: got %d %v, want %d %v", c.src, got, ok, c.want, c.ok)
		}
	}
}
