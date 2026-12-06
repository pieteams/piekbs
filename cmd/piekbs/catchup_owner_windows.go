//go:build fts5 && windows

package main

import "os"

// processAlive reports whether pid belongs to a running process. OpenProcess
// fails when the process no longer exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = p.Release()
	return true
}
