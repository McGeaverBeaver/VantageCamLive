package sun

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolve(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("start_date") != "2026-12-03" {
			t.Errorf("date %s", r.URL.RawQuery)
		}
		w.Write([]byte(`{"daily":{"sunrise":["2026-12-03T07:30"],"sunset":["2026-12-03T16:45"]}}`))
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 3, 17, 0, 0, 0, time.Local)
	r := &Resolver{Cfg: Config{DayStartHour: 6, DayEndHour: 20, Source: "sun"}, Dir: t.TempDir(), BaseURL: srv.URL,
		Now: func() time.Time { return now }}
	if m, s := r.WriteMode(context.Background()); m != "NIGHT" || s != "sun" {
		t.Fatal(m, s) // the clock would say DAY at 17:00
	}
	if r.Mode() != "NIGHT" {
		t.Fatal(r.Mode())
	}
	now = time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	r.Cfg.OffsetMinutes = 30
	if m, _ := r.Resolve(context.Background()); m != "DAY" {
		t.Fatal(m)
	}
	now = time.Date(2026, 12, 3, 7, 45, 0, 0, time.Local) // before sunrise+30
	if m, _ := r.Resolve(context.Background()); m != "NIGHT" {
		t.Fatal(m)
	}
	if calls.Load() != 1 {
		t.Fatalf("fetched %d times; the day should be cached", calls.Load())
	}
}

func TestClockFallback(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 19, 0, 0, 0, time.Local)
	r := &Resolver{Cfg: Config{DayStartHour: 6, DayEndHour: 20, Source: "sun"}, Dir: dir,
		BaseURL: "http://127.0.0.1:1", Now: func() time.Time { return now }}
	if m, s := r.Resolve(context.Background()); m != "DAY" || s != "clock" {
		t.Fatal(m, s)
	}
	os.WriteFile(filepath.Join(dir, "day_night"), []byte("garbage"), 0o644)
	if r.Mode() != "DAY" {
		t.Fatal("bad file must fall back to the clock")
	}
	r.Cfg.Source = "clock"
	os.WriteFile(filepath.Join(dir, "day_night"), []byte("NIGHT"), 0o644)
	if r.Mode() != "DAY" {
		t.Fatal("clock mode ignores the file")
	}
}
