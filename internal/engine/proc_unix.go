//go:build !windows

package engine

import (
	"io"
	"os/exec"
	"syscall"
)

func hideWindow(*exec.Cmd) {}

// politeStop sends SIGTERM: FFmpeg finishes the RTMP session cleanly.
func politeStop(cmd *exec.Cmd, _ io.Writer) {
	if cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
}
