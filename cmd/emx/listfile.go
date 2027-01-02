package main

import (
	"bytes"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ehsan200/em-xray/internal/cfscan"
)

// Choosing a file of addresses without typing its path: the ones used before,
// then whatever in the likely folders reads as a list.

const (
	listReadWhole = 4 << 20 // files up to this size are counted, not just recognized
	listsShown    = 15
	filesKept     = 5
)

// describeList says what list of addresses a file holds, ok=false if it isn't
// one: IPs, CIDRs and A-B ranges, or masscan -oJ output.
func describeList(path string) (string, bool) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	whole := st.Size() <= listReadWhole
	size := int64(listReadWhole)
	if !whole {
		size = 64 << 10
	}
	b, err := io.ReadAll(io.LimitReader(f, size))
	if err != nil {
		return "", false
	}
	if bytes.ContainsAny(b[:1], "[{") {
		n := bytes.Count(b, []byte(`"ip"`))
		if n == 0 || !bytes.Contains(b, []byte(`"ports"`)) {
			return "", false
		}
		if !whole {
			return fmt.Sprintf("scan result, %d MB", st.Size()>>20), true
		}
		return fmt.Sprintf("scan result, %d addresses", n), true
	}
	if !whole {
		b = b[:bytes.LastIndexByte(b, '\n')+1] // the last line may be cut
	}
	set, _, err := cfscan.ParseList(bytes.NewReader(b), 0)
	if err != nil {
		return "", false
	}
	if !whole {
		return fmt.Sprintf("list, %d MB", st.Size()>>20), true
	}
	return fmt.Sprintf("list, %d addresses", set.Len()), true
}

// findLists returns the lists in dirs, files used before first.
func findLists(recent, dirs []string) (found []string, descs []string) {
	add := func(path string) {
		if slices.Contains(found, path) || len(found) == listsShown {
			return
		}
		if d, ok := describeList(path); ok {
			found, descs = append(found, path), append(descs, d)
		}
	}
	for _, p := range recent {
		add(p)
	}
	for _, dir := range dirs {
		files, err := os.ReadDir(dir)
		if err != nil || len(files) > 2000 {
			continue
		}
		for _, f := range files {
			ext := strings.ToLower(filepath.Ext(f.Name()))
			if f.IsDir() || strings.HasPrefix(f.Name(), ".") ||
				!slices.Contains([]string{"", ".txt", ".json", ".lst", ".list", ".csv", ".cidr"}, ext) {
				continue
			}
			add(filepath.Join(dir, f.Name()))
		}
	}
	return found, descs
}

// listDirs are the folders a list is likely in: here, the home folder, and
// that of whoever called sudo.
func listDirs() []string {
	var dirs []string
	if d, err := os.Getwd(); err == nil {
		dirs = append(dirs, d)
	}
	if d, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, d)
	}
	if u, err := user.Lookup(os.Getenv("SUDO_USER")); err == nil {
		dirs = append(dirs, u.HomeDir)
	}
	return dirs
}

// askList asks for a file of addresses. all offers Cloudflare's ranges too,
// returned as "".
func askList(all bool) (string, bool) {
	files, descs := findLists(loadClean().Files, listDirs())
	var items []selectItem
	if all {
		items = append(items, selectItem{"All of Cloudflare", "its published ranges, 1.5 million addresses"})
	}
	first := len(items)
	for i, f := range files {
		items = append(items, selectItem{f, descs[i]})
	}
	items = append(items, selectItem{"Another file…", "type its path"}, selectItem{"← Back", ""})
	i, ok := runSelect("Which addresses? (IPs or ranges like 192.0.2.0/24, one per line, or masscan -oJ)", items)
	switch {
	case !ok || i == len(items)-1:
		return "", false
	case i < first:
		return "", true
	case i < first+len(files):
		return rememberList(files[i-first]), true
	}
	path, ok := runInput("File", "")
	if !ok || path == "" {
		return "", false
	}
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(path, "~/") {
		path = filepath.Join(home, path[2:])
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if _, err := os.Stat(path); err != nil {
		notify("error: %v", err)
		return "", false
	}
	return rememberList(path), true
}

func rememberList(path string) string {
	st := loadClean()
	st.Files = append([]string{path}, slices.DeleteFunc(st.Files, func(f string) bool { return f == path })...)
	st.Files = st.Files[:min(len(st.Files), filesKept)]
	storeClean(st)
	return path
}

// addrStrings formats addresses.
func addrStrings(addrs []netip.Addr) []string {
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = a.String()
	}
	return out
}
