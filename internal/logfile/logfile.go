// Package logfile is a size-capped log file for runs with no console, such
// as the Windows service: when the file passes MaxBytes it moves to .1 (the
// old .1 to .2, and so on) and a fresh file starts.
package logfile

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// File is an io.Writer that rotates by size. The zero value is unusable;
// use Open.
type File struct {
	Path     string
	MaxBytes int64
	Keep     int

	mu   sync.Mutex
	f    *os.File
	size int64
}

// Open appends to path, rotating at maxBytes and keeping keep old files.
func Open(path string, maxBytes int64, keep int) (*File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	l := &File{Path: path, MaxBytes: maxBytes, Keep: keep}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *File) open() error {
	f, err := os.OpenFile(l.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.size = f, st.Size()
	return nil
}

func (l *File) rotate() {
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
	for i := l.Keep - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", l.Path, i), fmt.Sprintf("%s.%d", l.Path, i+1))
	}
	if l.Keep > 0 {
		_ = os.Rename(l.Path, l.Path+".1")
	} else {
		_ = os.Remove(l.Path)
	}
	_ = l.open()
}

// Write appends p, rotating first when the file is full.
func (l *File) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil || (l.MaxBytes > 0 && l.size+int64(len(p)) > l.MaxBytes && l.size > 0) {
		l.rotate()
	}
	if l.f == nil {
		return 0, os.ErrClosed
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

// Close closes the current file.
func (l *File) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
