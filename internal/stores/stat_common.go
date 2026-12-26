package stores

import (
	"errors"
	"fmt"
)

// FileIdentity holds the platform stat metadata used for directory and file version checks.
type FileIdentity struct {
	Dev         uint64
	Ino         uint64
	BirthtimeNs int64
	MtimeNs     int64
	Size        int64
}

// Some Linux filesystems omit creation time entirely. Use an explicit
// unavailable marker instead of ctime, which changes when publishing an
// atomic rename or creating another file in the parent directory. Device,
// inode and the file's modification time and size remain part of the proof.
const birthTimeUnavailable int64 = -1

func stableBirthTime(ns int64) int64 {
	if ns == 0 {
		return birthTimeUnavailable
	}
	return ns
}

// IdentityString formats "dev:ino:birthtimeNs", returning an error if ino or birthtimeNs is zero.
func IdentityString(dev, ino uint64, birthtimeNs int64) (string, error) {
	if ino == 0 || birthtimeNs == 0 {
		return "", errors.New("Cannot identify the history file version")
	}
	return fmt.Sprintf("%d:%d:%d", dev, ino, birthtimeNs), nil
}

// FileVersionString formats "dev:ino:birthtimeNs:mtimeNs:size", returning an error if ino or birthtimeNs is zero.
func FileVersionString(dev, ino uint64, birthtimeNs, mtimeNs, size int64) (string, error) {
	id, err := IdentityString(dev, ino, birthtimeNs)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%d:%d", id, mtimeNs, size), nil
}

// PathIdentity returns "dev:ino:birthtimeNs" for path.
func PathIdentity(path string) (string, error) {
	dev, ino, btimeNs, _, _, err := FileStatIdentity(path)
	if err != nil {
		return "", err
	}
	return IdentityString(dev, ino, btimeNs)
}

// PathFileVersion returns "dev:ino:birthtimeNs:mtimeNs:size" for path.
func PathFileVersion(path string) (string, error) {
	dev, ino, btimeNs, mtimeNs, size, err := FileStatIdentity(path)
	if err != nil {
		return "", err
	}
	return FileVersionString(dev, ino, btimeNs, mtimeNs, size)
}

// FDFileVersion returns "dev:ino:birthtimeNs:mtimeNs:size" for an open file descriptor.
func FDFileVersion(fd uintptr) (string, error) {
	dev, ino, btimeNs, mtimeNs, size, err := FDStatIdentity(fd)
	if err != nil {
		return "", err
	}
	return FileVersionString(dev, ino, btimeNs, mtimeNs, size)
}

// SameDirectory reports whether two paths resolve to the same physical directory inode (non-zero ino).
func SameDirectory(first, second string) bool {
	devA, inoA, _, _, _, errA := FileStatIdentity(first)
	if errA != nil || inoA == 0 {
		return false
	}
	devB, inoB, _, _, _, errB := FileStatIdentity(second)
	if errB != nil || inoB == 0 {
		return false
	}
	return devA == devB && inoA == inoB
}

// DevInoString returns "dev:ino" for path if it exists and can be stat'd.
func DevInoString(path string) (string, bool) {
	dev, ino, _, _, _, err := FileStatIdentity(path)
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("%d:%d", dev, ino), true
}
