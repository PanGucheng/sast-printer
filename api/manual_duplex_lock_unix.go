//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package api

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockManualDuplexFile(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}
