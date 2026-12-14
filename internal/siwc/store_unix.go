//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package siwc

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

func tryLock(file *os.File) (bool, error) {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
		return true, nil
	}
	return false, err
}

func privateMode(mode os.FileMode) bool     { return mode.Perm()&0077 == 0 }
func protect(data []byte) ([]byte, error)   { return data, nil }
func unprotect(data []byte) ([]byte, error) { return data, nil }
