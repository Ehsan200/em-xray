package vpn

import (
	"os"
	"syscall"
)

// chownLike gives f the owner of the file st describes.
func chownLike(f *os.File, st os.FileInfo) error {
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok || (int(s.Uid) == os.Geteuid() && int(s.Gid) == os.Getegid()) {
		return nil
	}
	return f.Chown(int(s.Uid), int(s.Gid))
}
