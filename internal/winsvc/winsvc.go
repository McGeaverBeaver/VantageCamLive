// Package winsvc runs VantageCam Live as a Windows service: install and
// remove it, start and stop it, and run under the Service Control Manager.
//
// The service is "VantageCamLive", starts automatically at boot (delayed, so
// the network and GPU drivers are up) and restarts itself after a crash or a
// failed exit. It runs `vantagecam.exe service-run` as LocalSystem.
package winsvc

import (
	"context"
	"errors"
)

const (
	Name        = "VantageCamLive"
	DisplayName = "VantageCam Live"
	Description = "Streams the camera to YouTube with overlays, the BRB screen and the watchdog."
)

// ErrNotWindows is returned by every call on other systems.
var ErrNotWindows = errors.New("the Windows service is only available on Windows")

// RunFunc is the program body. It returns when ctx ends (the service was
// stopped) or on its own; a non-zero code makes Windows restart the service.
type RunFunc func(ctx context.Context) int
