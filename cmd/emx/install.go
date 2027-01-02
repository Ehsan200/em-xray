package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/ehsan200/em-xray/internal/selfupdate"
	"github.com/spf13/cobra"
)

const defaultInstallPath = "/usr/local/bin/emx"

func installCmd() *cobra.Command {
	var previous, noRestart bool
	c := &cobra.Command{
		Use:   "install [file or folder]",
		Short: "install an emx build you uploaded to this server, without GitHub",
		Long: "Replaces the installed emx with a build you copied here, restarts everything on\n" +
			"it and checks that it works. If it doesn't, the previous build is put back.\n" +
			"Your configuration is kept.\n\n" +
			"  on your computer:  make build-linux && scp dist/emx-linux-amd64 SERVER:\n" +
			"  on the server:     chmod +x emx-linux-amd64 && sudo ./emx-linux-amd64 install\n\n" +
			"Run from an uploaded binary it installs that binary. Otherwise give a file, or a\n" +
			"folder (default: the current one) to take the most recently uploaded build in it.\n" +
			"Release archives (emx-vX.Y.Z-linux-amd64.tar.gz) work as they are.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := installedPath()
			if previous {
				if len(args) > 0 {
					return fmt.Errorf("--previous takes no file")
				}
				return installBuild(cmd, target+".prev", target, noRestart)
			}
			src := ""
			if len(args) == 1 {
				src = args[0]
			} else if self, err := executable(); err == nil && !sameFile(self, target) {
				src = self
			} else {
				src = "."
			}
			return installUploaded(cmd, src, target, noRestart)
		},
	}
	c.Flags().BoolVar(&previous, "previous", false, "go back to the build that was installed before this one")
	c.Flags().BoolVar(&noRestart, "no-restart", false, "only replace the binary; the running daemon stays on the old build")
	return c
}

// installUploaded installs src, a build or a folder holding some.
func installUploaded(cmd *cobra.Command, src, target string, noRestart bool) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if st.IsDir() {
		dir := src
		if src, err = newestBuild(dir, target, runtime.GOOS, runtime.GOARCH); err != nil {
			return err
		}
	}
	if sameFile(src, target) {
		return fmt.Errorf("%s is the installed emx itself: give the uploaded file", src)
	}
	return installBuild(cmd, src, target, noRestart)
}

// installBuild puts src in target's place, keeping the old build as
// target.prev, and brings the daemon up on it. A build that doesn't come up is
// taken out again.
func installBuild(cmd *cobra.Command, src, target string, noRestart bool) error {
	out := cmd.OutOrStdout()
	staged, err := selfupdate.Stage(src, target)
	if err != nil {
		return err
	}
	defer os.Remove(staged) // no-op once renamed
	// Running it proves it is a whole emx for this system before anything is
	// replaced.
	ver, err := buildVersion(cmd.Context(), staged)
	if err != nil {
		return fmt.Errorf("%s does not run on this %s/%s server: %w", src, runtime.GOOS, runtime.GOARCH, err)
	}
	oldVer, oldErr := buildVersion(cmd.Context(), target)
	g, err := guardUpdate(cmd, target, oldVer)
	if err != nil {
		return err
	}
	from := "nothing"
	// Going back to .prev itself leaves nothing older to keep.
	if oldErr == nil {
		from = oldVer
		if src != target+".prev" {
			if err := g.keepBinary(); err != nil {
				return err
			}
		}
	}
	if err := os.Rename(staged, target); err != nil {
		return err
	}
	exePath, exePathErr = target, nil // the daemon and its unit must use the installed path
	fmt.Fprintf(out, "installed %s (was %s) from %s\n", ver, from, src)
	if noRestart {
		fmt.Fprintln(out, "restart the daemon to run it:  emx restart")
		return nil
	}
	if err := g.finish(cmd, ver); err != nil {
		return err
	}
	if runtime.GOOS == "linux" && os.Geteuid() == 0 && !systemdUnitInstalled() {
		fmt.Fprintln(out, "to start emx on boot:  sudo emx systemd install --system --now")
	}
	return nil
}

var versionLineRe = regexp.MustCompile(`(?m)^emx (\S+)$`)

// buildVersion runs an emx binary to learn its version.
func buildVersion(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, bin, "version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w %s", err, strings.TrimSpace(string(b)))
	}
	m := versionLineRe.FindStringSubmatch(string(b))
	if m == nil {
		return "", fmt.Errorf("it is not an emx build")
	}
	if strings.Contains(string(b), "xray none") {
		return "", fmt.Errorf("it was built without xray (use `make build-linux`)")
	}
	return m[1], nil
}

// installedPath is the emx this server uses: what its systemd unit starts, else
// the one in PATH, else the documented place.
func installedPath() string {
	path := ""
	if unit, err := unitPath(os.Geteuid() == 0); err == nil && runtime.GOOS == "linux" {
		if b, err := os.ReadFile(unit); err == nil {
			path = unitExe(string(b))
		}
	}
	if path == "" {
		if p, err := exec.LookPath("emx"); err == nil {
			path, _ = filepath.Abs(p)
		}
	}
	if path == "" {
		path = defaultInstallPath
	}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		path = r
	}
	return path
}

// unitExe is the binary a unit starts, "" when it isn't a plain emx (an old
// bug left units pointing at an update's temp file).
func unitExe(unit string) string {
	for line := range strings.Lines(unit) {
		if cmd, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart="); ok {
			exe, _, _ := strings.Cut(cmd, " start")
			if filepath.IsAbs(exe) && filepath.Base(exe) == "emx" {
				return exe
			}
		}
	}
	return ""
}

func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// newestBuild finds the most recently uploaded emx build in dir (or one folder
// down, where a release archive unpacks), skipping ones named for another
// system and the installed one.
func newestBuild(dir, installed, goos, goarch string) (string, error) {
	var best string
	var bestTime time.Time
	for _, pattern := range []string{"emx", "emx-*", "emx-*/emx"} {
		found, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, f := range found {
			st, err := os.Stat(f)
			if err != nil || !st.Mode().IsRegular() || sameFile(f, installed) || !buildFor(relName(dir, f), goos, goarch) {
				continue
			}
			if best == "" || st.ModTime().After(bestTime) {
				best, bestTime = f, st.ModTime()
			}
		}
	}
	if best == "" {
		return "", fmt.Errorf("no emx build for %s/%s in %s (looked for emx, emx-%s-%s and emx-*.tar.gz)", goos, goarch, dir, goos, goarch)
	}
	return best, nil
}

// relName is f as seen from dir, so dir's own name says nothing about a build.
func relName(dir, f string) string {
	if r, err := filepath.Rel(dir, f); err == nil {
		return r
	}
	return f
}

// buildFor reports whether a file name can be a build for goos/goarch.
func buildFor(name, goos, goarch string) bool {
	for _, other := range []string{"linux", "darwin"} {
		if other != goos && strings.Contains(name, other) {
			return false
		}
	}
	for _, other := range []string{"amd64", "arm64"} {
		if other != goarch && strings.Contains(name, other) {
			return false
		}
	}
	ext := filepath.Ext(name)
	return strings.HasSuffix(name, ".tar.gz") || (ext != ".prev" && ext != ".sha256" && ext != ".txt" && ext != ".zip")
}
