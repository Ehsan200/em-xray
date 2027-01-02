package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/paths"
	"github.com/spf13/cobra"
)

// What `emx update` and `emx install` do so a new build can't cost anything:
// the database is copied before the binary is replaced, the old binary stays
// beside the new one, a build that doesn't come up is taken out again, and the
// configuration is counted before and after.

// keepBackups is how many pre-update database copies are kept.
const keepBackups = 5

type updateGuard struct {
	target string // the installed binary
	oldVer string // "" when there was none
	prev   string // where the old binary is kept, "" = nothing to go back to
	db     string
	backup string // "" when there was no database yet
	rows   map[string]int
	served bool // xray was running before, so a failure now is the new build's
}

// guardUpdate prepares the way back. Nothing has been changed when it fails.
func guardUpdate(cmd *cobra.Command, target, oldVer string) (*updateGuard, error) {
	g := &updateGuard{target: target, oldVer: oldVer, db: paths.Default().DB(), served: currentXrayPID(cmd) != 0}
	switch _, err := os.Stat(g.db); {
	case errors.Is(err, fs.ErrNotExist): // new server
	case err != nil:
		return nil, err
	default:
		if g.rows, err = xray.ConfigRows(g.db); err != nil {
			return nil, fmt.Errorf("nothing was changed: can't read the database: %w", err)
		}
		dir := filepath.Join(filepath.Dir(g.db), "backups")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("nothing was changed: %w", err)
		}
		g.backup = filepath.Join(dir, "emx-"+time.Now().UTC().Format("20060102-150405.000")+".db")
		if err := xray.Snapshot(g.db, g.backup); err != nil {
			return nil, fmt.Errorf("nothing was changed: can't back up the database: %w", err)
		}
		pruneBackups(dir, keepBackups)
		fmt.Fprintf(cmd.OutOrStdout(), "database backed up to %s\n", g.backup)
	}
	return g, nil
}

// keepBinary keeps the installed binary as target.prev.
func (g *updateGuard) keepBinary() error {
	prev := g.target + ".prev"
	if err := os.Remove(prev); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	if err := os.Link(g.target, prev); err != nil {
		return fmt.Errorf("nothing was changed: can't keep the current build: %w", err)
	}
	g.prev = prev
	return nil
}

// finish brings the daemon up on the new build and checks that the whole
// configuration is there; otherwise it puts the old build back.
func (g *updateGuard) finish(cmd *cobra.Command, ver string) error {
	err := finishUpdate(cmd, ver)
	lost := g.checkRows()
	if err == nil {
		err = lost
	}
	out := cmd.OutOrStdout()
	if err == nil {
		if g.rows != nil {
			fmt.Fprintf(out, "data:    all there (%d inbounds, %d entries, %d subscriptions)\n",
				g.rows["inbounds"], g.rows["xray_entries"], g.rows["subscriptions"])
		}
		return nil
	}
	hint := ""
	if g.backup != "" {
		hint = "\nyour database from before is in " + g.backup
	}
	// Going back helps only if the old build worked.
	if g.prev == "" || (!g.served && lost == nil) {
		return fmt.Errorf("%w%s", err, hint)
	}
	fmt.Fprintf(out, "%s does not work here: %v\nputting %s back…\n", ver, err, g.oldVer)
	if rerr := os.Rename(g.prev, g.target); rerr != nil {
		return fmt.Errorf("%w; putting the previous build back failed too: %v%s", err, rerr, hint)
	}
	if rerr := finishUpdate(cmd, g.oldVer); rerr != nil {
		return fmt.Errorf("%w; the previous build %s is back, but: %v%s", err, g.oldVer, rerr, hint)
	}
	return fmt.Errorf("%s was not kept, %s is running again: %w%s", ver, g.oldVer, err, hint)
}

// checkRows compares the configuration with what it was before.
func (g *updateGuard) checkRows() error {
	if g.rows == nil {
		return nil
	}
	now, err := xray.ConfigRows(g.db)
	if err != nil {
		return fmt.Errorf("check the database: %w", err)
	}
	return compareRows(g.rows, now)
}

func compareRows(before, now map[string]int) error {
	for t, n := range before {
		if now[t] < n {
			return fmt.Errorf("the database has %d rows in %s, %d before the update", now[t], t, n)
		}
	}
	return nil
}

// pruneBackups deletes all but the newest keep backups made by guardUpdate.
func pruneBackups(dir string, keep int) {
	old, _ := filepath.Glob(filepath.Join(dir, "emx-[0-9]*-[0-9]*.db"))
	sort.Strings(old) // the name starts with the time
	for len(old) > keep {
		_ = os.Remove(old[0])
		old = old[1:]
	}
}
