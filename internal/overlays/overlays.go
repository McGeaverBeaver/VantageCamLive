// Package overlays runs the background loops that keep the overlay images
// FFmpeg reads up to date: the top-left sponsor rotation, the top-right
// show/hide sponsor, the weather and alerts card, and the sunrise/sunset
// day/night switch. A port of the "background managers" in start.sh, with
// the same files, so the encoder graph and the WebUI see no difference.
//
// Every image is replaced with an atomic rename: FFmpeg re-reads these
// files while it runs and must never see half a PNG.
package overlays

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/render"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sponsors"
	"github.com/McGeaverBeaver/VantageCamLive/internal/sun"
	"github.com/McGeaverBeaver/VantageCamLive/internal/weather"
)

// Slots as sponsors.json and the ads folders name them.
const (
	SlotTL = "topleft"
	SlotTR = "topright"
)

// Config holds the timings (start.sh defaults).
type Config struct {
	TLRotate       time.Duration // OVERLAYAD_ROTATE_TIMER
	TRShow, TRHide time.Duration // TR_SHOW_SECONDS, TR_HIDE_SECONDS
	ScaleTL        int           // SCALE_TL, used when the layout has no size
	ScaleTR        int           // SCALE_TR
	AlertsInterval time.Duration // ALERTS_UPDATE_INTERVAL
	FlashOn        string        // FLASH_ON_DURATION, seconds as text for the playlist
	FlashOff       string        // FLASH_OFF_DURATION
	WeatherEnabled bool          // WEATHER_ENABLED
}

func envSeconds(get func(string) string, k string, d float64) time.Duration {
	v, err := strconv.ParseFloat(strings.TrimSpace(get(k)), 64)
	if err != nil || v < 0 {
		v = d
	}
	return time.Duration(v * float64(time.Second))
}

func envInt(get func(string) string, k string, d int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(get(k))); err == nil && v > 0 {
		return v
	}
	return d
}

func envDur(get func(string) string, k, d string) string {
	v := strings.TrimSpace(get(k))
	if _, err := strconv.ParseFloat(v, 64); err != nil {
		return d
	}
	return v
}

// ConfigFromEnv reads the same variables start.sh did.
func ConfigFromEnv() Config { return configFrom(os.Getenv) }

func configFrom(get func(string) string) Config {
	return Config{
		TLRotate:       envSeconds(get, "OVERLAYAD_ROTATE_TIMER", 30),
		TRShow:         envSeconds(get, "TR_SHOW_SECONDS", 20),
		TRHide:         envSeconds(get, "TR_HIDE_SECONDS", 300),
		ScaleTL:        envInt(get, "SCALE_TL", 500),
		ScaleTR:        envInt(get, "SCALE_TR", 400),
		AlertsInterval: envSeconds(get, "ALERTS_UPDATE_INTERVAL", 900),
		FlashOn:        envDur(get, "FLASH_ON_DURATION", "0.7"),
		FlashOff:       envDur(get, "FLASH_OFF_DURATION", "0.3"),
		WeatherEnabled: strings.ToLower(strings.TrimSpace(get("WEATHER_ENABLED"))) != "false",
	}
}

// Manager owns the loops.
type Manager struct {
	Cfg      Config
	Files    engine.Files
	Layout   *layout.Store
	Sponsors *sponsors.Store
	Sun      *sun.Resolver
	Weather  *weather.Service // nil = no weather card
	Logf     func(format string, a ...any)
	// Event records a timeline entry (events.jsonl).
	Event func(typ, msg, level string)
	// Sleep waits d or until ctx ends (false). Tests replace it.
	Sleep func(ctx context.Context, d time.Duration) bool

	refreshMu sync.Mutex
}

func (m *Manager) logf(format string, a ...any) {
	if m.Logf != nil {
		m.Logf(format, a...)
	}
}

func (m *Manager) sleep(ctx context.Context, d time.Duration) bool {
	if m.Sleep != nil {
		return m.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// File names next to the ones engine.Files knows (start.sh names).
func (m *Manager) p(name string) string    { return filepath.Join(m.Files.Dir, name) }
func (m *Manager) WeatherFlashPNG() string { return m.p("weather_combined_flash.png") }
func (m *Manager) WeatherMeta() string     { return m.p("weather_combined_meta.txt") }
func (m *Manager) adPNG(slot string) string {
	if slot == SlotTL {
		return m.Files.AdPNGTL()
	}
	return m.Files.AdPNGTR()
}

// Mode is DAY or NIGHT for sponsor rotation: the precomputed solar answer
// in sun mode, else the fixed clock.
func (m *Manager) Mode() string {
	if m.Sun == nil {
		return "DAY"
	}
	return m.Sun.Mode()
}

// box is a slot's current size: re-read every pass so logos are redrawn at
// the size picked in the WebUI and stay crisp after a resize.
func (m *Manager) box(key string, scale int) (int, int) {
	w, h := scale, scale
	if m.Layout != nil {
		if b, ok := m.Layout.Load()[key]; ok && b.W > 0 && b.H > 0 {
			w, h = b.W, b.H
		}
	}
	return w, h
}

func fileHash(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// drawAd fits a sponsor image into w x h (centred, top-aligned) and puts
// it on air.
func (m *Manager) drawAd(src, dst string, w, h int) error {
	img, err := render.Load(src)
	if err != nil {
		m.logf("[Ad] Error processing %s: %v", src, err)
		return err
	}
	return render.SavePNG(dst, render.Contain(img, w, h))
}

func (m *Manager) blank(slot string, w, h int) { _ = render.Blank(m.adPNG(slot), w, h) }

// show puts one sponsor on air unless it is already there at this size.
func (m *Manager) show(slot, file string, w, h int, last *string) {
	key := fileHash(file) + fmt.Sprintf("-%dx%d", w, h)
	if key == *last && exists(m.adPNG(slot)) {
		return
	}
	if m.drawAd(file, m.adPNG(slot), w, h) == nil {
		*last = key
	}
}

func atLeast(d, floor time.Duration) time.Duration { return max(d, floor) }

// RunTL rotates the top-left sponsors: each one for TLRotate, the list
// re-read every round, cut short when day turns to night.
func (m *Manager) RunTL(ctx context.Context) {
	last := ""
	hold := atLeast(m.Cfg.TLRotate, time.Second)
	for ctx.Err() == nil {
		w, h := m.box("tl", m.Cfg.ScaleTL)
		mode := m.Mode()
		files := m.Sponsors.Eligible(SlotTL, mode)
		if len(files) == 0 {
			m.blank(SlotTL, w, h)
			last = ""
			if !m.sleep(ctx, time.Minute) {
				return
			}
			continue
		}
		for _, f := range files {
			if m.Mode() != mode {
				break
			}
			m.show(SlotTL, f, w, h, &last)
			if !m.sleep(ctx, hold) {
				return
			}
			m.Sponsors.RecordAirtime(SlotTL, mode, filepath.Base(f), hold.Seconds())
		}
	}
}

// RunTR shows one top-right sponsor for TRShow, then nothing for TRHide,
// then the next.
func (m *Manager) RunTR(ctx context.Context) {
	last, idx := "", 0
	show, hide := atLeast(m.Cfg.TRShow, time.Second), atLeast(m.Cfg.TRHide, time.Second)
	for ctx.Err() == nil {
		w, h := m.box("tr", m.Cfg.ScaleTR)
		mode := m.Mode()
		files := m.Sponsors.Eligible(SlotTR, mode)
		if len(files) == 0 {
			m.blank(SlotTR, w, h)
			last = ""
			if !m.sleep(ctx, time.Minute) {
				return
			}
			continue
		}
		if idx >= len(files) {
			idx = 0
		}
		m.show(SlotTR, files[idx], w, h, &last)
		if !m.sleep(ctx, show) {
			return
		}
		m.Sponsors.RecordAirtime(SlotTR, mode, filepath.Base(files[idx]), show.Seconds())
		m.blank(SlotTR, w, h)
		last = ""
		if !m.sleep(ctx, hide) {
			return
		}
		idx++
	}
}

// RunSun re-resolves sunrise/sunset every minute (the fetch is cached per
// day) and notes each day/night switch on the timeline.
func (m *Manager) RunSun(ctx context.Context) {
	if m.Sun == nil || m.Sun.Cfg.Source != "sun" {
		return
	}
	lastMode := ""
	for {
		mode, _ := m.Sun.WriteMode(ctx)
		if mode != "" && mode != lastMode {
			if lastMode != "" && m.Event != nil {
				m.Event("sponsor", fmt.Sprintf("Switched to %s sponsors (solar)", mode), "info")
			}
			lastMode = mode
		}
		if !m.sleep(ctx, time.Minute) {
			return
		}
	}
}

// RefreshWeather draws the weather and alerts card once and points the
// playlist at it. It reports whether a red warning is flashing.
func (m *Manager) RefreshWeather(ctx context.Context) (flashing bool) {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	flashing, _ = m.refreshWeather(ctx)
	return flashing
}

// RefreshNow is the admin page's "Refresh weather" button.
func (m *Manager) RefreshNow(ctx context.Context) (bool, string) {
	if m.Weather == nil {
		return false, "the weather overlay is turned off"
	}
	if !m.refreshMu.TryLock() {
		return false, "refresh already in progress"
	}
	defer m.refreshMu.Unlock()
	if _, err := m.refreshWeather(ctx); err != nil {
		return false, err.Error()
	}
	return true, "weather overlay refreshed"
}

func (m *Manager) refreshWeather(ctx context.Context) (bool, error) {
	c, ok := m.Weather.Combine(ctx)
	if !ok {
		return m.metaFlashing(), errors.New("weather could not be fetched (forecast and alerts both failed)")
	}
	if err := render.SavePNG(m.Files.WeatherPNG(), c.Normal); err != nil {
		m.logf("[Weather] Could not write the overlay: %v", err)
		return m.metaFlashing(), fmt.Errorf("could not write the overlay: %v", err)
	}
	flash := m.WeatherFlashPNG()
	if c.Flash != nil {
		_ = render.SavePNG(flash, c.Flash)
	} else if exists(flash) {
		// Never delete the flash frame while a running encoder's playlist
		// may still name it (a missing concat entry kills FFmpeg): overwrite
		// it with the normal frame instead.
		if data, err := os.ReadFile(m.Files.WeatherPNG()); err == nil {
			_ = render.WriteFileAtomic(flash, data)
		}
	}
	list := engine.StillPlaylist(m.Files.WeatherPNG())
	if c.NeedsFlash && exists(flash) {
		list = engine.FlashPlaylist(m.Files.WeatherPNG(), flash, m.Cfg.FlashOn, m.Cfg.FlashOff)
	}
	_ = render.WriteFileAtomic(m.Files.WeatherList(), []byte(list))
	_ = render.WriteFileAtomic(m.WeatherMeta(), []byte(c.Meta()))
	return c.NeedsFlash, nil
}

func (m *Manager) metaFlashing() bool {
	data, err := os.ReadFile(m.WeatherMeta())
	return err == nil && strings.Contains(string(data), "needs_flash=1")
}

// RunWeather refreshes the card every AlertsInterval, or every minute while
// a warning flashes. Weather icons are fetched first (once).
func (m *Manager) RunWeather(ctx context.Context) {
	if m.Weather == nil {
		return
	}
	if !m.sleep(ctx, 5*time.Second) {
		return
	}
	if err := m.Weather.DownloadIcons(ctx); err != nil {
		m.logf("[Weather] Icon download failed (%v) - using text-only icons", err)
	}
	every := atLeast(m.Cfg.AlertsInterval, time.Minute)
	for ctx.Err() == nil {
		wait := every
		if m.RefreshWeather(ctx) {
			wait = time.Minute
		}
		if !m.sleep(ctx, wait) {
			return
		}
	}
}

// Run starts every loop and returns when ctx ends and they have stopped.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	loops := []func(context.Context){m.RunSun, m.RunTL, m.RunTR}
	if m.Cfg.WeatherEnabled && m.Weather != nil {
		loops = append(loops, m.RunWeather)
	}
	for _, f := range loops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f(ctx)
		}()
	}
	wg.Wait()
}
