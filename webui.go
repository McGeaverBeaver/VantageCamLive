// Package vantagecamlive carries the admin page inside the Go binary, so the
// Windows build is one file. Docker can still override it with
// /admin_ui.html, the path the Python server reads.
package vantagecamlive

import _ "embed"

// AdminUI is admin_ui.html, served unchanged.
//
//go:embed admin_ui.html
var AdminUI []byte

// AppIcon is the Windows icon (tray, app window, installer).
//
//go:embed installer/vantagecam.ico
var AppIcon []byte
