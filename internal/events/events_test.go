package events

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecordAndRead(t *testing.T) {
	l := &Log{File: filepath.Join(t.TempDir(), "events.jsonl")}
	clock := int64(1000)
	l.Now = func() time.Time { clock++; return time.Unix(clock, 0) }
	l.Record("encoder_start", "started", "")
	l.Record("camera_down", "rtsp://u:secretpw@cam/x unreachable", "")
	l.Record("custom", "x", "bogus")
	// a partial line written by a crash must not break reading
	f, _ := os.OpenFile(l.File, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString("{\"ts\":12\n")
	_ = f.Close()

	evs := l.Read(10, 0, nil)
	if len(evs) != 3 || evs[0].Type != "custom" || evs[0].Level != "info" {
		t.Fatal(evs)
	}
	if evs[1].Level != "error" || strings.Contains(evs[1].Msg, "secretpw") {
		t.Fatal(evs[1])
	}
	if evs[2].Level != "success" {
		t.Fatal(evs[2])
	}
	if got := l.Read(10, 1003, nil); len(got) != 1 {
		t.Fatal(got)
	}
	if got := l.Read(10, 0, []string{"encoder_start"}); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestPythonFormatCompatible(t *testing.T) {
	l := &Log{File: filepath.Join(t.TempDir(), "events.jsonl")}
	_ = os.WriteFile(l.File, []byte(`{"ts":1700000000,"type":"boot","level":"info","msg":"Container started"}`+"\n"), 0o644)
	evs := l.Read(5, 0, nil)
	if len(evs) != 1 || evs[0].Msg != "Container started" {
		t.Fatal(evs)
	}
	l.Record("boot", "<b>&</b>", "")
	b, _ := os.ReadFile(l.File)
	if !strings.Contains(string(b), `"msg":"<b>&</b>"`) {
		t.Fatal(string(b))
	}
}

func TestTrim(t *testing.T) {
	l := &Log{File: filepath.Join(t.TempDir(), "events.jsonl")}
	var sb strings.Builder
	for i := 0; i < 3100; i++ {
		fmt.Fprintf(&sb, `{"ts":%d,"type":"boot","level":"info","msg":"%s"}`+"\n", i, strings.Repeat("x", 80))
	}
	_ = os.WriteFile(l.File, []byte(sb.String()), 0o644)
	l.Record("boot", "last", "")
	b, _ := os.ReadFile(l.File)
	if n := strings.Count(string(b), "\n"); n != maxEvents {
		t.Fatal(n)
	}
	if evs := l.Read(1, 0, nil); evs[0].Msg != "last" {
		t.Fatal(evs)
	}
}
