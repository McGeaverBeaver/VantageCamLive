//go:build windows

package engine

import (
	"io"
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// hideWindow stops a console window flashing up for every FFmpeg launch.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}

// politeStop types "q" into FFmpeg's stdin, its own clean-exit key: Windows
// has no SIGTERM to send a console-less process.
func politeStop(_ *exec.Cmd, stdin io.Writer) {
	if stdin != nil {
		_, _ = stdin.Write([]byte("q"))
	}
}
