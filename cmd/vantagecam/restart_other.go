//go:build !windows

package main

import (
	"errors"
	"os"
	"syscall"
)

const isWindows = false

// underSystemd is true when systemd started this process (the Linux
// install's vantagecam.service sets Restart=always).
func underSystemd() bool { return os.Getenv("INVOCATION_ID") != "" }

// restartService stops this process cleanly; systemd starts it again.
func restartService() error {
	if !underSystemd() {
		return errors.New("only the Windows service or the systemd service restarts itself")
	}
	return syscall.Kill(os.Getpid(), syscall.SIGTERM)
}
