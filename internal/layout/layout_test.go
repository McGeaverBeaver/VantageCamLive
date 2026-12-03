package layout

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func store(t *testing.T) *Store {
	d := t.TempDir()
	return &Store{JSONPath: filepath.Join(d, "l.json"), ShPath: filepath.Join(d, "l.sh"), Getenv: func(string) string { return "" }}
}

func TestDefaults(t *testing.T) {
	l := store(t).Load()
	if l["tr"] != (Box{2140, 20, 400, 400, true}) || l["weather"] != (Box{1640, 920, 900, 500, true}) || l["facts"].Enabled {
		t.Fatal(l)
	}
}

func TestLoadClampsAndKeepsPythonFormat(t *testing.T) {
	s := store(t)
	_ = os.WriteFile(s.JSONPath, []byte(`{"canvas":{"width":2560,"height":1440},"overlays":{
		"tl":{"x":-50,"y":10.5,"w":"600","h":5,"enabled":0},
		"weather":{"x":5000,"y":5000,"w":900,"h":500},
		"facts":"junk"}}`), 0o644)
	l := s.Load()
	if l["tl"] != (Box{0, 10, 600, 32, false}) {
		t.Fatal(l["tl"])
	}
	if l["weather"] != (Box{1660, 940, 900, 500, true}) {
		t.Fatal(l["weather"])
	}
	if l["facts"] != s.Defaults()["facts"] {
		t.Fatal(l["facts"])
	}
}

func TestSaveRoundtripAndFragment(t *testing.T) {
	s := store(t)
	l := s.Defaults()
	l["facts"] = Box{10, 10, 100, 100, true}
	if _, err := s.Save(l); err != nil {
		t.Fatal(err)
	}
	if got := s.Load(); got["facts"] != (Box{10, 10, 100, 100, true}) {
		t.Fatal(got)
	}
	sh, _ := os.ReadFile(s.ShPath)
	if !strings.Contains(string(sh), "LAYOUT_FACTS_ENABLED=1\n") || !strings.HasPrefix(string(sh), "LAYOUT_TL_X=20\n") {
		t.Fatal(string(sh))
	}
}
