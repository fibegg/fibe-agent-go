//go:build darwin

package stores

import (
	"syscall"
)

// FileStatIdentity returns cross-platform file identity fields for path:
// (dev, ino, birthtimeNs, mtimeNs, size).
func FileStatIdentity(path string) (dev uint64, ino uint64, birthtimeNs int64, mtimeNs int64, size int64, err error) {
	var st syscall.Stat_t
	if err = syscall.Stat(path, &st); err != nil {
		return 0, 0, 0, 0, 0, err
	}
	return statIdentityFromDarwin(&st), st.Ino, timespecNs(st.Birthtimespec), timespecNs(st.Mtimespec), st.Size, nil
}

// FDStatIdentity returns cross-platform file identity fields for an open file descriptor:
// (dev, ino, birthtimeNs, mtimeNs, size).
func FDStatIdentity(fd uintptr) (dev uint64, ino uint64, birthtimeNs int64, mtimeNs int64, size int64, err error) {
	var st syscall.Stat_t
	if err = syscall.Fstat(int(fd), &st); err != nil {
		return 0, 0, 0, 0, 0, err
	}
	return statIdentityFromDarwin(&st), st.Ino, timespecNs(st.Birthtimespec), timespecNs(st.Mtimespec), st.Size, nil
}

func statIdentityFromDarwin(st *syscall.Stat_t) uint64 {
	return uint64(uint32(st.Dev))
}

func timespecNs(ts syscall.Timespec) int64 {
	return ts.Sec*1_000_000_000 + ts.Nsec
}
