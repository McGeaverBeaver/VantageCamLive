package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/McGeaverBeaver/VantageCamLive/internal/engine"
	"github.com/McGeaverBeaver/VantageCamLive/internal/events"
	"github.com/McGeaverBeaver/VantageCamLive/internal/layout"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
	"github.com/McGeaverBeaver/VantageCamLive/internal/redact"
	"github.com/McGeaverBeaver/VantageCamLive/internal/relays"
	"github.com/McGeaverBeaver/VantageCamLive/internal/rtmprelay"
	"github.com/McGeaverBeaver/VantageCamLive/internal/secrets"
)

// logger prints timestamped, redacted lines like start.sh's log().
func logger(w io.Writer) func(string) {
	return func(line string) {
		fmt.Fprintf(w, "[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), redact.Redact(line))
	}
}

// runEngine is `vantagecam run`: the whole broadcast in one process.
func runEngine(store *secrets.Store, stdout io.Writer) int {
	logf := logger(stdout)
	logf(fmt.Sprintf("VantageCam Live %s starting", Version))

	// Secrets still passed as plain environment variables move into the
	// store, then leave this process's environment so no child inherits them.
	if ok, unset := store.Migrate(logf); ok {
		for _, k := range unset {
			_ = os.Unsetenv(k)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dir := paths.ConfigDir()
	files := engine.Files{Dir: dir}
	rel := &relays.Relays{Store: store, Opt: relays.OptionsFromEnv()}
	cfg := engine.ConfigFromEnv()
	e := &engine.Engine{
		Cfg:    cfg,
		Files:  files,
		Relays: rel,
		Relay:  rtmprelay.New(logf),
		Events: events.Default(),
		Layout: layout.Default(),
		Runner: &engine.ExecRunner{Binary: cfg.FFmpeg, ProgressFile: files.Progress(), LogFile: files.FFmpegLog(), Logf: logf},
		Logf:   logf,
	}
	_, ingestHost, ingestPort := engine.ParseIngest(cfg.YouTubeURL)
	e.Health = &engine.NetHealth{
		CameraAddr:  func() (string, int) { f := e.Facts(); return f.RTSPHost, f.RTSPPort },
		RelayOn:     func() bool { return e.Facts().CameraRelay },
		RelayURL:    fmt.Sprintf("rtsp://127.0.0.1:%d/%s", relays.RTSPPort, relays.CameraPath),
		IngestHost:  ingestHost,
		IngestPort:  ingestPort,
		FFprobe:     cfg.FFprobe,
		CameraInput: func() string { return e.Facts().CameraInputURL },
	}
	if err := e.Run(ctx); err != nil {
		logf("ERROR: " + err.Error())
		return 1
	}
	logf("Shutting down...")
	return 0
}
