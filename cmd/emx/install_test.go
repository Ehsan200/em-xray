package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNewestBuild(t *testing.T) {
	dir := t.TempDir()
	at := time.Now().Add(-time.Hour)
	put := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Minute)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	check := func(want string) {
		t.Helper()
		if got, err := newestBuild(dir, filepath.Join(dir, "emx"), "linux", "amd64"); got != want || (err != nil) != (want == "") {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	put("emx") // the installed one
	put("emx-linux-arm64")
	put("emx-v1.2.3-darwin-amd64.tar.gz")
	put("emx-notes.txt")
	check("")
	check2 := put("emx-v1.2.3-linux-amd64.tar.gz")
	check(check2)
	check(put("emx-linux-amd64/emx"))
	check(put("emx-linux-amd64-new"))
}

func TestUnitExe(t *testing.T) {
	for unit, want := range map[string]string{
		genUnit("/opt/emx/emx", true):                        "/opt/emx/emx",
		genUnit("/usr/local/bin/.emx-update-12", true):       "",
		"[Service]\nExecStart=emx start --foreground\n":      "",
		"[Service]\nExecStart=/a b/emx start --foreground\n": "/a b/emx",
	} {
		if got := unitExe(unit); got != want {
			t.Errorf("unitExe(%q) = %q, want %q", unit, got, want)
		}
	}
}

func TestCompareRowsAndPrune(t *testing.T) {
	before := map[string]int{"inbounds": 2, "xray_entries": 1}
	if err := compareRows(before, map[string]int{"inbounds": 2, "xray_entries": 1, "vpns": 0}); err != nil {
		t.Error(err)
	}
	if compareRows(before, map[string]int{"inbounds": 2}) == nil {
		t.Error("a lost table was not noticed")
	}
	dir := t.TempDir()
	for _, n := range []string{"emx-20270101-000000.000.db", "emx-20270102-000000.000.db", "emx-20270103-000000.000.db", "emx-mine.db"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pruneBackups(dir, 2)
	left, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(left) != 3 || filepath.Base(left[0]) != "emx-20270102-000000.000.db" {
		t.Errorf("left: %v", left)
	}
}
