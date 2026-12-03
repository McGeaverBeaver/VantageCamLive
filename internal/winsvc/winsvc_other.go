//go:build !windows

package winsvc

// Install is Windows only.
func Install(exe string, args ...string) error { return ErrNotWindows }

// Uninstall is Windows only.
func Uninstall() error { return ErrNotWindows }

// Start is Windows only.
func Start() error { return ErrNotWindows }

// Stop is Windows only.
func Stop() error { return ErrNotWindows }

// State is Windows only.
func State() (string, error) { return "", ErrNotWindows }

// IsService is always false off Windows.
func IsService() bool { return false }

// Run is Windows only.
func Run(run RunFunc) error { return ErrNotWindows }
