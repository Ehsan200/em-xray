package xray

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
)

// Protecting the database across an update. Both functions read the file as it
// is, without the schema migration Open does, and work while a daemon uses it.

// userTables hold what the user configured; the rest is counters and fetched
// nodes that come back by themselves.
var userTables = []string{"inbounds", "inbound_users", "xray_entries", "subscriptions", "sub_node_overrides", "vpns", "settings"}

func openRaw(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err // opening would create an empty database
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout = 10000"); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Snapshot writes a complete, consistent copy of the database at path to dst,
// and checks that the copy is sound.
func Snapshot(path, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("%s exists already", dst)
	}
	db, err := openRaw(path)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec("VACUUM INTO ?", dst); err != nil {
		os.Remove(dst)
		return err
	}
	// It holds keys and passwords, like the original.
	if err := os.Chmod(dst, 0o600); err != nil {
		return err
	}
	cp, err := openRaw(dst)
	if err != nil {
		return err
	}
	defer cp.Close()
	var res string
	if err := cp.QueryRow("PRAGMA integrity_check").Scan(&res); err != nil {
		return err
	}
	if res != "ok" {
		return fmt.Errorf("the copy is damaged: %s", res)
	}
	return nil
}

// ConfigRows counts the user's rows per table; tables an older build doesn't
// have are left out.
func ConfigRows(path string) (map[string]int, error) {
	db, err := openRaw(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	out := map[string]int{}
	for _, t := range userTables {
		var n int
		switch err := db.QueryRow("SELECT COUNT(*) FROM " + t).Scan(&n); {
		case err == nil:
			out[t] = n
		case !strings.Contains(err.Error(), "no such table"):
			return nil, err
		}
	}
	return out, nil
}
