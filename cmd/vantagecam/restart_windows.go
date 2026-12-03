//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

const isWindows = true

func underSystemd() bool { return false }

// restartService starts a separate helper that stops and starts the
// service; a service cannot restart itself from inside.
func restartService() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	const (
		detached         = 0x00000008
		newProcessGroup  = 0x00000200
		breakawayFromJob = 0x01000000
		noWindow         = 0x08000000
	)
	start := func(flags uint32) error {
		cmd := exec.Command(exe, "service", "restart")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: flags}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	if err := start(detached | newProcessGroup | breakawayFromJob | noWindow); err != nil {
		return start(detached | newProcessGroup | noWindow)
	}
	return nil
}
