//go:build windows

package secrets

import "os"

// On Windows, file mode bits do not control who can read a file. The data
// folder (%ProgramData%\VantageCamLive) is locked to SYSTEM and Administrators
// by the installer, and the service runs as LocalSystem, so files created
// inside it inherit that access list.
func restrictFile(*os.File) error { return nil }

func tightenPath(string) bool { return false }
