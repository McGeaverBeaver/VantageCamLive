package secrets

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type env map[string]string

func newStore(t *testing.T) (*Store, env, *[]string) {
	t.Helper()
	dir := t.TempDir()
	e := env{}
	logs := &[]string{}
	s := &Store{
		File:      filepath.Join(dir, "secrets.json"),
		DockerDir: filepath.Join(dir, "run_secrets"),
		Getenv:    func(k string) string { return e[k] },
	}
	return s, e, logs
}

func migrate(s *Store, logs *[]string) (bool, []string) {
	return s.Migrate(func(l string) { *logs = append(*logs, l) })
}

func stored(t *testing.T, s *Store) map[string]string {
	t.Helper()
	b, err := os.ReadFile(s.File)
	if err != nil {
		t.Fatal(err)
	}
	var d fileData
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d.Secrets
}

func TestMigratesEnvIntoOwnerOnlyStore(t *testing.T) {
	s, e, logs := newStore(t)
	e["YOUTUBE_KEY"] = "abcd-efgh-ijkl-mnop"
	e["RTSP_SOURCE"] = "rtsp://u:pw123456@cam/x"
	ok, unset := migrate(s, logs)
	if !ok || strings.Join(unset, ",") != "RTSP_SOURCE,YOUTUBE_KEY" {
		t.Fatal(ok, unset)
	}
	if stored(t, s)["youtube_key"] != "abcd-efgh-ijkl-mnop" {
		t.Fatal("not stored")
	}
	if st, _ := os.Stat(s.File); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
	joined := strings.Join(*logs, "\n")
	if !strings.Contains(joined, "Migrated YOUTUBE_KEY") || strings.Contains(joined, "abcd-efgh") || strings.Contains(joined, "pw123456") {
		t.Fatal(joined)
	}
}

func TestStoreWinsAfterEnvRemoved(t *testing.T) {
	s, e, logs := newStore(t)
	e["YOUTUBE_KEY"] = "abcd-efgh-ijkl-mnop"
	migrate(s, logs)
	delete(e, "YOUTUBE_KEY")
	if v, src := s.Lookup("youtube_key"); v != "abcd-efgh-ijkl-mnop" || src != "store" {
		t.Fatal(v, src)
	}
}

func TestWebUIReplacementSurvivesStaleEnv(t *testing.T) {
	s, e, logs := newStore(t)
	e["YOUTUBE_KEY"] = "old-key-1111-2222"
	migrate(s, logs)
	if err := s.Set("youtube_key", "new-key-3333-4444"); err != nil {
		t.Fatal(err)
	}
	migrate(s, logs)
	if s.Get("youtube_key") != "new-key-3333-4444" {
		t.Fatal(s.Get("youtube_key"))
	}
}

func TestChangedEnvIsTakenOver(t *testing.T) {
	s, e, logs := newStore(t)
	e["YOUTUBE_KEY"] = "old-key-1111-2222"
	migrate(s, logs)
	e["YOUTUBE_KEY"] = "rotated-key-5555"
	migrate(s, logs)
	if s.Get("youtube_key") != "rotated-key-5555" {
		t.Fatal(s.Get("youtube_key"))
	}
}

func TestCameraURLWithoutCredentialsStaysInEnv(t *testing.T) {
	s, e, logs := newStore(t)
	e["RTSP_SOURCE"] = "rtsp://192.168.1.5:554/stream"
	_, unset := migrate(s, logs)
	for _, u := range unset {
		if u == "RTSP_SOURCE" {
			t.Fatal(unset)
		}
	}
	if _, ok := stored(t, s)["rtsp_source"]; ok {
		t.Fatal("stored")
	}
	if _, src := s.Lookup("rtsp_source"); src != "environment" {
		t.Fatal(src)
	}
}

func TestAdminPasswordGeneratedOnceAndNeverLogged(t *testing.T) {
	s, _, logs := newStore(t)
	migrate(s, logs)
	pw := s.Get("admin_pass")
	if len(pw) < 20 || strings.Contains(strings.Join(*logs, "\n"), pw) {
		t.Fatal(pw)
	}
	migrate(s, logs)
	if s.Get("admin_pass") != pw {
		t.Fatal("regenerated")
	}
}

func TestExistingAdminPasswordKept(t *testing.T) {
	s, e, logs := newStore(t)
	e["ADMIN_PASS"] = "my-own-password"
	migrate(s, logs)
	if s.Get("admin_pass") != "my-own-password" {
		t.Fatal(s.Get("admin_pass"))
	}
}

func TestDockerSecretAndFilePrecedence(t *testing.T) {
	s, e, _ := newStore(t)
	_ = os.MkdirAll(s.DockerDir, 0o700)
	_ = os.WriteFile(filepath.Join(s.DockerDir, "youtube_key"), []byte("docker-key-1234\n"), 0o600)
	if err := s.Set("youtube_key", "store-key-9999"); err != nil {
		t.Fatal(err)
	}
	if v, src := s.Lookup("youtube_key"); v != "docker-key-1234" || src != "docker_secret" {
		t.Fatal(v, src)
	}
	alt := filepath.Join(filepath.Dir(s.File), "alt")
	_ = os.WriteFile(alt, []byte("file-key-5678"), 0o600)
	e["YOUTUBE_KEY_FILE"] = alt
	if v, src := s.Lookup("youtube_key"); v != "file-key-5678" || src != "file:YOUTUBE_KEY_FILE" {
		t.Fatal(v, src)
	}
}

func TestLoosePermissionsTightened(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses folder ACLs")
	}
	s, _, _ := newStore(t)
	_ = s.Set("ha_token", "tok-123456")
	_ = os.Chmod(s.File, 0o644)
	if !s.EnsurePermissions() {
		t.Fatal("not tightened")
	}
	if st, _ := os.Stat(s.File); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
}

func TestValidation(t *testing.T) {
	for _, c := range [][2]string{
		{"rtsp_source", "http://x"}, {"youtube_key", "abc def"}, {"youtube_key", "abc\n"},
		{"simulcast_urls", "rtmp://host/only-app"},
	} {
		if Validate(c[0], c[1]) == "" {
			t.Fatalf("%v should fail", c)
		}
	}
	if m := Validate("simulcast_urls", "rtmp://h/app/k1, rtmps://h2/app/k2"); m != "" {
		t.Fatal(m)
	}
}

func TestDescribeNeverContainsValues(t *testing.T) {
	s, _, _ := newStore(t)
	_ = s.Set("youtube_key", "abcd-efgh-ijkl-mnop")
	_ = s.Set("rtsp_source", "rtsp://u:pw123456@cam:554/x")
	_ = s.Set("simulcast_urls", "rtmp://h/app/simkey99999")
	_ = s.Set("discord_webhook_url", "https://discord.com/api/webhooks/1/tokzzzzzz")
	b, _ := json.Marshal(s.Describe())
	blob := string(b)
	for _, leak := range []string{"abcd-efgh", "pw123456", "simkey99999", "tokzzzzzz"} {
		if strings.Contains(blob, leak) {
			t.Fatal(leak)
		}
	}
	if !strings.Contains(blob, "rtsp://***:***@cam:554/x") || !strings.Contains(blob, "https://discord.com/••••") {
		t.Fatal(blob)
	}
}

func TestLiteralValues(t *testing.T) {
	s, _, _ := newStore(t)
	_ = s.Set("rtsp_source", "rtsp://u:pw123456@cam:554/x")
	_ = s.Set("simulcast_urls", "rtmp://h/app/simkey99999")
	got := strings.Join(s.LiteralValues(), "|")
	for _, want := range []string{"pw123456", "simkey99999"} {
		if !strings.Contains(got, want) {
			t.Fatal(got)
		}
	}
}

func TestRTMPSplit(t *testing.T) {
	p, ok := RTMPSplit("rtmps://a.rtmps.youtube.com/live2/KEY")
	if !ok || p != (RTMPParts{"rtmps", "a.rtmps.youtube.com", 443, "live2", "KEY"}) {
		t.Fatal(p)
	}
	p, ok = RTMPSplit("rtmp://x.facebook.com:80/rtmp/FB-1?s_bl=1")
	if !ok || p != (RTMPParts{"rtmp", "x.facebook.com", 80, "rtmp", "FB-1?s_bl=1"}) {
		t.Fatal(p)
	}
	if _, ok := RTMPSplit("srt://h:1/x"); ok {
		t.Fatal("srt accepted")
	}
}

func TestURLHelpers(t *testing.T) {
	if u, p := URLCredentials("rtsp://admin:pa/ss@10.0.0.2/stream"); u != "admin" || p != "pa/ss" {
		t.Fatal(u, p)
	}
	if h, port := RTSPHostPort("rtsp://u:p@cam.local:8554/x"); h != "cam.local" || port != 8554 {
		t.Fatal(h, port)
	}
	if h, port := RTSPHostPort("rtsp://[fe80::1]/x"); h != "fe80::1" || port != 554 {
		t.Fatal(h, port)
	}
}

// A secrets.json written by the Python store must load unchanged.
func TestReadsPythonWrittenFile(t *testing.T) {
	s, _, _ := newStore(t)
	py := `{
  "env_fingerprints": {"youtube_key": "abc"},
  "secrets": {"youtube_key": "py-key-123456", "bogus": "x", "ha_token": 5},
  "version": 1
}
`
	_ = os.WriteFile(s.File, []byte(py), 0o600)
	if v, src := s.Lookup("youtube_key"); v != "py-key-123456" || src != "store" {
		t.Fatal(v, src)
	}
	if _, src := s.Lookup("ha_token"); src != "unset" {
		t.Fatal(src)
	}
}
