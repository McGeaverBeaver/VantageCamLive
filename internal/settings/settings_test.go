package settings

import (
	"os"
	"strings"
	"testing"
)

func TestUpdateKeepsCommentsAndOrder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte("# mine\nVIDEO_FPS=30\nFOO=\"a b\"\nVIDEO_FPS=25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Update(dir, map[string]string{"VIDEO_FPS": "60", "ADMIN_BIND": "127.0.0.1", "FOO": ""}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(Path(dir))
	want := "# mine\nVIDEO_FPS=60\nADMIN_BIND=127.0.0.1\n"
	if string(data) != want {
		t.Fatalf("got %q want %q", data, want)
	}
	vals := Read(dir)
	if vals["VIDEO_FPS"] != "60" || vals["ADMIN_BIND"] != "127.0.0.1" || len(vals) != 2 {
		t.Fatalf("read %v", vals)
	}
}

func TestQuotedValuesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := Update(dir, map[string]string{"WEATHER_LOCATION": "Lake Simcoe, ON"}); err != nil {
		t.Fatal(err)
	}
	if got := Read(dir)["WEATHER_LOCATION"]; got != "Lake Simcoe, ON" {
		t.Fatalf("got %q", got)
	}
	data, _ := os.ReadFile(Path(dir))
	if !strings.HasPrefix(string(data), "# VantageCam Live settings") {
		t.Fatalf("no header: %q", data)
	}
}

func TestUpdateRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	if Update(dir, map[string]string{"lower": "x"}) == nil {
		t.Fatal("lowercase name accepted")
	}
	if Update(dir, map[string]string{"A": "x\nB=y"}) == nil {
		t.Fatal("line break accepted")
	}
}

func TestLoadDoesNotOverrideEnvironment(t *testing.T) {
	dir := t.TempDir()
	_ = Update(dir, map[string]string{"VCL_TEST_A": "file", "VCL_TEST_B": "file"})
	t.Setenv("VCL_TEST_A", "env")
	os.Unsetenv("VCL_TEST_B")
	t.Cleanup(func() { os.Unsetenv("VCL_TEST_B") })
	set := Load(dir)
	if os.Getenv("VCL_TEST_A") != "env" || os.Getenv("VCL_TEST_B") != "file" {
		t.Fatalf("A=%q B=%q", os.Getenv("VCL_TEST_A"), os.Getenv("VCL_TEST_B"))
	}
	if len(set) != 1 || set[0] != "VCL_TEST_B" {
		t.Fatalf("set %v", set)
	}
}
