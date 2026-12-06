//go:build fts5 && !windows

package main

import (
	"errors"
	"syscall"
)

// processAlive reports whether pid belongs to a running process.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
