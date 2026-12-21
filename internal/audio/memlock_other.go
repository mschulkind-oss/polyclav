//go:build !linux

package audio

const memlockSupported = false

func platformLockMemory() error { return nil }

func platformUnlockMemory() error { return nil }

func platformMemlockLimitString() string { return "unsupported" }
