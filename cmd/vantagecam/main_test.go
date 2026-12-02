package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretsCLI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("VANTAGECAM_CONFIG_DIR", dir)
	t.Setenv("VANTAGECAM_SECRETS_FILE", filepath.Join(dir, "secrets.json"))
	t.Setenv("VANTAGECAM_DOCKER_SECRETS_DIR", filepath.Join(dir, "none"))
	t.Setenv("YOUTUBE_KEY", "abcd-efgh-ijkl-mnop")
	var out, errb bytes.Buffer
	if code := run([]string{"secrets", "migrate"}, nil, &out, &errb); code != 0 {
		t.Fatal(code, errb.String())
	}
	if !strings.Contains(out.String(), "UNSET YOUTUBE_KEY") || strings.Contains(out.String(), "abcd-efgh") {
		t.Fatal(out.String())
	}
	out.Reset()
	if code := run([]string{"secrets", "set", "ha_token"}, strings.NewReader("tok-abcdef\n"), &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	if code := run([]string{"secrets", "has", "ha_token"}, nil, &out, &errb); code != 0 {
		t.Fatal("has")
	}
	out.Reset()
	run([]string{"redact"}, strings.NewReader("key abcd-efgh-ijkl-mnop and tok-abcdef\n"), &out, &errb)
	if out.String() != "key **** and ****\n" {
		t.Fatalf("%q", out.String())
	}
}
