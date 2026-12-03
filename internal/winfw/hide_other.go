//go:build !windows

package winfw

import "os/exec"

func hideWindow(*exec.Cmd) {}
