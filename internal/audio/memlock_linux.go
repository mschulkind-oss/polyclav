//go:build linux

package audio

import (
	"fmt"
	"syscall"
)

const (
	memlockSupported = true
	// RLIMIT_MEMLOCK is 8 on Linux (omitted from the frozen stdlib syscall package).
	rlimitMemlock = 8
)

func platformLockMemory() error {
	return syscall.Mlockall(syscall.MCL_CURRENT | syscall.MCL_FUTURE)
}

func platformUnlockMemory() error {
	return syscall.Munlockall()
}

func platformMemlockLimitString() string {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(rlimitMemlock, &rl); err != nil {
		return fmt.Sprintf("unknown (%v)", err)
	}
	return fmt.Sprintf("soft=%s hard=%s", formatRlimitBytes(rl.Cur), formatRlimitBytes(rl.Max))
}

func formatRlimitBytes(v uint64) string {
	if v == ^uint64(0) {
		return "unlimited"
	}
	const (
		kib = 1024
		mib = 1024 * 1024
	)
	switch {
	case v >= mib && v%mib == 0:
		return fmt.Sprintf("%d MiB", v/mib)
	case v >= kib && v%kib == 0:
		return fmt.Sprintf("%d KiB", v/kib)
	default:
		return fmt.Sprintf("%d B", v)
	}
}
