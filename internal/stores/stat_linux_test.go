//go:build linux

package stores

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLinuxStatIgnoresMutableChangeTimeWithoutBirthTime(t *testing.T) {
	stx := unix.Statx_t{Ino: 17, Size: 9}
	stx.Mtime.Sec = 20
	stx.Ctime.Sec = 21
	stx.Btime.Sec = 10 // masked off
	_, _, birth, _, _, err := statxToIdentity(&stx)
	require.NoError(t, err)
	require.Equal(t, birthTimeUnavailable, birth)
	stx.Ctime.Sec++
	_, _, renamed, _, _, err := statxToIdentity(&stx)
	require.NoError(t, err)
	require.Equal(t, birth, renamed)
	stx.Mask |= unix.STATX_BTIME
	_, _, birth, _, _, err = statxToIdentity(&stx)
	require.NoError(t, err)
	require.Equal(t, int64(10_000_000_000), birth)
	st := unix.Stat_t{Ino: 17, Size: 9}
	st.Ctim.Sec = 22
	_, _, legacy, _, _, err := statToIdentity(&st)
	require.NoError(t, err)
	require.Equal(t, birthTimeUnavailable, legacy)
}
