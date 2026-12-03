package logfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatesBySize(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	l, err := Open(p, 10, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"aaaaaaaa\n", "bbbbbbbb\n", "cccccccc\n", "dddddddd\n"} {
		if _, err := l.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	l.Close()
	read := func(name string) string { b, _ := os.ReadFile(name); return string(b) }
	if read(p) != "dddddddd\n" || read(p+".1") != "cccccccc\n" || read(p+".2") != "bbbbbbbb\n" {
		t.Fatalf("got %q %q %q", read(p), read(p+".1"), read(p+".2"))
	}
	if _, err := os.Stat(p + ".3"); err == nil {
		t.Fatal("kept too many")
	}
	if !strings.HasSuffix(read(p), "\n") {
		t.Fatal("bad content")
	}
}
