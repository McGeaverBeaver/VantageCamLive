package redact

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func r(s string) string { return RedactWith(s, nil) }

func TestRTSPCredentials(t *testing.T) {
	if got := r("rtsp://user:pass@192.168.4.71:8554/dock"); got != "rtsp://***:***@192.168.4.71:8554/dock" {
		t.Fatal(got)
	}
}

func TestRTSPPasswordWithAtSign(t *testing.T) {
	out := r("[rtsp @ 0x5] rtsp://admin:p@ss@w0rd@10.0.0.2/stream: 401")
	if strings.Contains(out, "p@ss") || !strings.Contains(out, "rtsp://***:***@10.0.0.2/stream") {
		t.Fatal(out)
	}
}

func TestRTMPSKey(t *testing.T) {
	if got := r("rtmps://a.rtmps.youtube.com/live2/abcd-efgh-ijkl-mnop"); got != "rtmps://a.rtmps.youtube.com/live2/****" {
		t.Fatal(got)
	}
}

func TestRTMPWithPortAndTeeSpec(t *testing.T) {
	out := r("[f=flv:onfail=ignore]rtmp://live-api-s.facebook.com:80/rtmp/FB-123?s_bl=1" +
		"|[f=flv:onfail=ignore]rtmp://live.twitch.tv/app/live_9876")
	for _, leak := range []string{"FB-123", "live_9876"} {
		if strings.Contains(out, leak) {
			t.Fatal(out)
		}
	}
	if !strings.Contains(out, "rtmp://live-api-s.facebook.com:80/rtmp/****") {
		t.Fatal(out)
	}
}

func TestIngestWithoutKeyUntouched(t *testing.T) {
	if got := r("rtmp://a.rtmp.youtube.com/live2"); got != "rtmp://a.rtmp.youtube.com/live2" {
		t.Fatal(got)
	}
}

func TestWebhookBearerParams(t *testing.T) {
	out := r("POST https://discord.com/api/webhooks/123/AbCdEf_tok failed; " +
		"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.x.y; " +
		"body refresh_token=1//0gSecret&client_secret=GOCSPX-zz")
	for _, leak := range []string{"AbCdEf_tok", "eyJhbGci", "1//0gSecret", "GOCSPX-zz"} {
		if strings.Contains(out, leak) {
			t.Fatalf("%q leaked in %q", leak, out)
		}
	}
}

func TestJSONStyleParam(t *testing.T) {
	if out := r(`{"refresh_token": "1//secretvalue", "ok": true}`); strings.Contains(out, "secretvalue") {
		t.Fatal(out)
	}
}

func TestLiterals(t *testing.T) {
	out := RedactWith("YouTube said: key abcd-efgh-ijkl-mnop is invalid", []string{"abcd-efgh-ijkl-mnop"})
	if out != "YouTube said: key **** is invalid" {
		t.Fatal(out)
	}
}

func TestShortLiteralsIgnored(t *testing.T) {
	if out := RedactWith("abc abc", []string{"abc"}); out != "abc abc" {
		t.Fatal(out)
	}
}

func TestLiteralSourceAndPanics(t *testing.T) {
	SetLiteralSource(func() (string, []string) { return "1", []string{"topsecret99"} })
	if out := Redact("x topsecret99 y"); out != "x **** y" {
		t.Fatal(out)
	}
	SetLiteralSource(func() (string, []string) { panic("boom") })
	if out := Redact("plain"); out != "plain" {
		t.Fatal(out)
	}
	SetLiteralSource(nil)
}

func TestObject(t *testing.T) {
	obj := map[string]any{"a": []any{"rtsp://u:p@h/x", map[string]any{"b": "rtmp://h/app/KEY123"}}, "n": 3}
	out := Object(obj).(map[string]any)
	a := out["a"].([]any)
	if a[0] != "rtsp://***:***@h/x" || a[1].(map[string]any)["b"] != "rtmp://h/app/****" || out["n"] != 3 {
		t.Fatal(out)
	}
}

func TestWriterAndFilter(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	_, _ = w.Write([]byte("first rtsp://u:pw@h/x\nsecond rtmp://h/app/KE"))
	_, _ = w.Write([]byte("Y9\n"))
	_, _ = w.Write([]byte("tail token=abcdef"))
	_ = w.Close()
	want := "first rtsp://***:***@h/x\nsecond rtmp://h/app/****\ntail token=****"
	if buf.String() != want {
		t.Fatalf("%q", buf.String())
	}
	buf.Reset()
	if err := Filter(strings.NewReader("a rtsp://u:pw@h/x\nb\xff\n"), &buf); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "a rtsp://***:***@h/x\nb�\n" {
		t.Fatalf("%q", buf.String())
	}
}

func TestScrubFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ffmpeg.log")
	if err := os.WriteFile(p, []byte("ok line\nrtsp://cam:hunter22@1.2.3.4/x refused\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if !ScrubFile(p, 1<<20) {
		t.Fatal("expected change")
	}
	data, _ := os.ReadFile(p)
	if strings.Contains(string(data), "hunter22") || !strings.Contains(string(data), "ok line") {
		t.Fatal(string(data))
	}
	if st, _ := os.Stat(p); runtime.GOOS != "windows" && st.Mode().Perm() != 0o640 {
		t.Fatal(st.Mode())
	}
	if ScrubFile(p, 1<<20) {
		t.Fatal("second scrub should be a no-op")
	}
}
