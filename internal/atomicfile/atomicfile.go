// Package atomicfile replaces files so a reader never sees half of one.
//
// FFmpeg reads the overlay pictures and their playlists while the program
// swaps them. On Linux a rename over an open file always works. On Windows
// it fails with "Access is denied" while any other program has the target
// open (FFmpeg opens files without delete sharing), so:
//
//   - Write leaves a file alone when it already holds the same bytes. A
//     playlist FFmpeg keeps open for the whole broadcast is rewritten with
//     the same text on every scene change; that is now a no-op.
//   - Replace retries a refused rename for a short while: FFmpeg holds a
//     picture only for the moment it reads it, and an antivirus scan of the
//     freshly written temporary file passes just as quickly.
package atomicfile

import (
	"bytes"
	"os"
	"path/filepath"
	"time"
)

// RetryFor is how long Replace keeps trying a rename Windows refused.
var RetryFor = 3 * time.Second

// Write replaces path with data through a temporary file in the same folder.
// Nothing is written when path already holds exactly data.
func Write(path string, data []byte, perm os.FileMode) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, perm)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return werr
	}
	if err := Replace(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Replace renames tmp over path, retrying for RetryFor while Windows says
// another program has path (or tmp) open. On other systems it is os.Rename.
func Replace(tmp, path string) error {
	err := os.Rename(tmp, path)
	if err == nil || !busy(err) {
		return err
	}
	deadline := time.Now().Add(RetryFor)
	wait := 10 * time.Millisecond
	for time.Now().Before(deadline) {
		time.Sleep(wait)
		if err = os.Rename(tmp, path); err == nil || !busy(err) {
			return err
		}
		wait = min(wait*2, 200*time.Millisecond)
	}
	return err
}
