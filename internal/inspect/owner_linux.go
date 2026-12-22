package inspect

import (
	"os"
	"syscall"
)

// checkDatabase refuses anything but a regular file owned by the current user: another
// user (root) would leave -shm and -wal files that serve cannot open.
func checkDatabase(path string) error {
	info, err := os.Lstat(path)
	switch {
	case err != nil:
		return fail("db_unreadable")
	case info.Mode()&os.ModeSymlink != 0:
		return fail("db_is_symlink")
	case !info.Mode().IsRegular():
		return fail("db_not_regular")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(os.Geteuid()) {
		return fail("db_owner_mismatch")
	}
	return nil
}
