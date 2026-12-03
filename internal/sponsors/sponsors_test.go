package sponsors

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScheduleAndLedger(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	s := &Store{Dir: dir, Now: func() time.Time { return now }}
	ads := filepath.Join(dir, "ads", "topleft", "DAY")
	os.MkdirAll(ads, 0o755)
	for _, n := range []string{"b.png", "a.JPG", "c.webp", "notes.txt", "old.png"} {
		os.WriteFile(filepath.Join(ads, n), []byte("x"), 0o644)
	}
	if got := s.Scan("topleft", "DAY"); strings.Join(got, ",") != "a.JPG,b.png,c.webp,old.png" {
		t.Fatal(got)
	}
	end, start, off := "2026-11-30", "2026-12-10", false
	s.SetEntry("topleft", "DAY", "old.png", Update{End: &end})
	s.SetEntry("topleft", "DAY", "c.webp", Update{Start: &start})
	s.SetEntry("topleft", "DAY", "b.png", Update{Enabled: &off})
	bad := "next week"
	if e, _ := s.SetEntry("topleft", "DAY", "a.JPG", Update{Start: &bad}); e.Start != "" || !e.Enabled {
		t.Fatal(e)
	}
	if _, err := s.SetEntry("middle", "DAY", "a.JPG", Update{}); err == nil {
		t.Fatal("bad slot accepted")
	}
	got := s.Eligible("topleft", "DAY")
	if len(got) != 1 || filepath.Base(got[0]) != "a.JPG" {
		t.Fatal(got)
	}

	s.RecordAirtime("topleft", "DAY", got[0], 30)
	s.RecordAirtime("topleft", "DAY", "a.JPG", 30.9)
	st := s.Stats()["topleft/DAY/a.JPG"]
	if st.Impressions != 2 || st.Seconds != 60 || st.Days["2026-12-03"] != 60 {
		t.Fatalf("%+v", st)
	}
	r := s.Report(30)
	if r.Rows[0].Name != "a.JPG" || r.Rows[0].Airtime != "0h 01m" {
		t.Fatalf("%+v", r.Rows[0])
	}
	statuses := map[string]string{}
	for _, row := range r.Rows {
		statuses[row.Name] = row.Status
	}
	if statuses["old.png"] != "ended 2026-11-30" || statuses["c.webp"] != "starts 2026-12-10" || statuses["b.png"] != "disabled" {
		t.Fatal(statuses)
	}
	if !strings.Contains(s.CSV(30), "topleft,DAY,a.JPG,live,,,2,0h 01m,0h 01m,2026-12-03 12:00,") {
		t.Fatal(s.CSV(30))
	}
	s.Forget("topleft", "DAY", "a.JPG")
	if _, ok := s.Stats()["topleft/DAY/a.JPG"]; ok {
		t.Fatal("not forgotten")
	}
}

func TestReadsPythonFiles(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "ads"), 0o755)
	os.WriteFile(filepath.Join(dir, "ads", "sponsors.json"), []byte(`{
  "topright/NIGHT/x.png": {"enabled": false, "end": "", "note": "Acme", "start": ""},
  "topright/DAY/y.png": {"note": "only a note"}
}`), 0o644)
	os.WriteFile(filepath.Join(dir, "sponsor_stats.json"), []byte(`{"topright/DAY/y.png": {"days": {"2026-12-01": 40}, "first_shown": 1, "impressions": 2, "last_shown": 5, "seconds": 40}}`), 0o644)
	s := &Store{Dir: dir}
	sch := s.Schedule()
	if sch["topright/NIGHT/x.png"].Enabled || sch["topright/NIGHT/x.png"].Note != "Acme" || !sch["topright/DAY/y.png"].Enabled {
		t.Fatal(sch)
	}
	if s.Stats()["topright/DAY/y.png"].Seconds != 40 {
		t.Fatal(s.Stats())
	}
}
