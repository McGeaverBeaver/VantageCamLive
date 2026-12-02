//go:build !windows

package secrets

import "os"

func restrictFile(f *os.File) error { return f.Chmod(0o600) }

func tightenPath(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm()&0o077 == 0 {
		return false
	}
	return os.Chmod(path, 0o600) == nil
}
