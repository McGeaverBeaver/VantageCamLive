//go:build windows

package admin

import "os/exec"

func ownGroup(cmd *exec.Cmd) {}

// FFmpeg has no console to receive Ctrl+C here, so the preview is ended
// outright; it writes nothing that needs a clean close.
func signalGroup(cmd *exec.Cmd, kill bool) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
