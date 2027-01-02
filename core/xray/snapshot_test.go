package xray

import (
	"os"
	"path/filepath"
	"testing"
)

// The copy is taken while the daemon has the database open, and is complete.
func TestSnapshotOfLiveDatabase(t *testing.T) {
	dir := t.TempDir()
	path, dst := filepath.Join(dir, "emx.db"), filepath.Join(dir, "copy.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, n := range []string{"a", "b"} {
		if err := s.CreateEntry(&XrayEntry{Name: n, Outbound: `{}`, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := Snapshot(path, dst); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(dst); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	rows, err := ConfigRows(dst)
	if err != nil || rows["xray_entries"] != 2 {
		t.Fatalf("rows %v, %v", rows, err)
	}
	if _, ok := rows["inbound_users"]; !ok || len(rows) != len(userTables) {
		t.Errorf("tables missing from %v: a renamed table would go unchecked", rows)
	}
	if Snapshot(filepath.Join(dir, "none.db"), dst+"2") == nil {
		t.Error("copied a database that doesn't exist")
	}
	if Snapshot(path, dst) == nil {
		t.Error("overwrote an existing copy")
	}
	if _, err := os.Stat(dst); err != nil {
		t.Errorf("a failed snapshot removed an earlier copy: %v", err)
	}
}
