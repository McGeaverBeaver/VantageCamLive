//go:build !windows

package main

import (
	"fmt"
	"io"
)

func runWindow(_ []string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "the app window is Windows only; open", localAdminURL("/"), "in a browser")
	return 2
}

func runTray(_ []string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "the tray icon is Windows only")
	return 2
}
