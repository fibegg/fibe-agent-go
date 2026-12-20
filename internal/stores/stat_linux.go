//go:build linux

package stores

import (
	"errors"

	"golang.org/x/sys/unix"
)

// FileStatIdentity returns cross-platform file identity fields for path:
// (dev, ino, birthtimeNs, mtimeNs, size).
// Uses statx(2) with STATX_BTIME, falling back to Ctime when STATX_BTIME is unavailable or zero.
func FileStatIdentity(path string) (dev uint64, ino uint64, birthtimeNs int64, mtimeNs int64, size int64, err error) {
	var stx unix.Statx_t
	err = unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &stx)
	if err == nil {
		return statxToIdentity(&stx)
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		var st unix.Stat_t
		if err2 := unix.Stat(path, &st); err2 != nil {
			return 0, 0, 0, 0, 0, err2
		}
		return statToIdentity(&st)
	}
	return 0, 0, 0, 0, 0, err
}

// FDStatIdentity returns cross-platform file identity fields for an open file descriptor:
// (dev, ino, birthtimeNs, mtimeNs, size).
// Uses statx(2) with AT_EMPTY_PATH and STATX_BTIME, falling back to Ctime when STATX_BTIME is unavailable or zero.
func FDStatIdentity(fd uintptr) (dev uint64, ino uint64, birthtimeNs int64, mtimeNs int64, size int64, err error) {
	var stx unix.Statx_t
	err = unix.Statx(int(fd), "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &stx)
	if err == nil {
		return statxToIdentity(&stx)
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		var st unix.Stat_t
		if err2 := unix.Fstat(int(fd), &st); err2 != nil {
			return 0, 0, 0, 0, 0, err2
		}
		return statToIdentity(&st)
	}
	return 0, 0, 0, 0, 0, err
}

func statxToIdentity(stx *unix.Statx_t) (uint64, uint64, int64, int64, int64, error) {
	dev := unix.Mkdev(stx.Dev_major, stx.Dev_minor)
	mtimeNs := stx.Mtime.Sec*1_000_000_000 + int64(stx.Mtime.Nsec)
	var btimeNs int64
	if stx.Mask&unix.STATX_BTIME != 0 {
		btimeNs = stx.Btime.Sec*1_000_000_000 + int64(stx.Btime.Nsec)
	}
	if btimeNs == 0 {
		btimeNs = stx.Ctime.Sec*1_000_000_000 + int64(stx.Ctime.Nsec)
	}
	return dev, stx.Ino, btimeNs, mtimeNs, int64(stx.Size), nil
}

func statToIdentity(st *unix.Stat_t) (uint64, uint64, int64, int64, int64, error) {
	mtimeNs := st.Mtim.Sec*1_000_000_000 + st.Mtim.Nsec
	ctimeNs := st.Ctim.Sec*1_000_000_000 + st.Ctim.Nsec
	return uint64(st.Dev), uint64(st.Ino), ctimeNs, mtimeNs, st.Size, nil
}
