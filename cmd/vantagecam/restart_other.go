//go:build !windows

package main

import "errors"

const isWindows = false

func restartService() error { return errors.New("only the Windows service restarts itself") }
