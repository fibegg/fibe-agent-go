package trustedfs

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

func statMtimeMs(st *unix.Stat_t) float64 {
	return float64(st.Mtim.Sec)*1000.0 + float64(st.Mtim.Nsec)/1e6
}

func statModTime(st *unix.Stat_t) time.Time {
	return time.Unix(st.Mtim.Sec, st.Mtim.Nsec)
}

func statIdentity(st *unix.Stat_t) string {
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}
