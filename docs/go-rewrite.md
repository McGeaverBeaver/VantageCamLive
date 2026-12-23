# Go rewrite

VantageCam Live is being rewritten in Go so one program runs both the Docker
image and a native Windows install (service, app window, setup wizard,
installer). Decided by Bob on 2026-12-02: full rewrite, not a gradual mix.

Until the Go version has been proven on real hardware, **the Docker image keeps
running the Python/bash version** and nothing in the image changes. The Go code
lives beside it:

```
go.mod
cmd/vantagecam/      the program (subcommands for now, the supervisor later)
internal/<package>/   one package per area, each with tests
```

Run the tests with `go test ./...`; the end-to-end engine test needs FFmpeg and
a MediaMTX binary (`VCL_MEDIAMTX=/path/to/mediamtx go test ./internal/engine -run Integration`).
Also run `GOOS=windows go vet ./...` to check the Windows build.
Python tests still run with `python3 -m unittest discover -s tests`.

## Compatibility rule

The Go version reads and writes the **same files** in the config folder as the
Python version (`secrets.json`, `events.jsonl`, sponsors, scenes, Lake Facts
library and so on), so an existing install moves over without re-entering
anything. Config folder: `/config` in Docker, `%ProgramData%\VantageCamLive` on
Windows, `VANTAGECAM_CONFIG_DIR` overrides both.

## Port map and status

| Python / bash today | Go package | Status |
|---|---|---|
| `secrets_store.py` | `internal/secrets` | Done |
| `redact.py` | `internal/redact` | Done |
| `events.py` | `internal/events` | Done |
| `relays.py` (MediaMTX config) | `internal/relays` | Done |
| `rtmp_relay.py` (adds the stream key) | `internal/rtmprelay` | Done (runs in-process) |
| `start.sh` (supervisor, ffmpeg pipelines, fallback) | `internal/engine`, `internal/pipeline` | Done: direct and local-preview modes, BRB fallback, encoder priority (NVENC/AMF/Quick Sync/VAAPI/x264), GPU step-down; `vantagecam run` |
| `watchdog.py` | `internal/watchdog`, `internal/notify` (Discord) | Done: runs inside `vantagecam run`; talks to the engine directly instead of PID files and signals, still writes `restart_hold` and `watchdog_state.json` |
| `youtube_api.py` | `internal/youtube` | Done (same `youtube_snapshot.json` cache, including `live_broadcasts` from the vertical-stream change) |
| `ingest_probe.py` | `internal/ingest` | Done: boot preflight and the refused-publish diagnosis |
| `weather.py` (overlay + alerts) | `internal/weather`, `internal/render` (drawing, Pillow-compatible paste) | Done: Open-Meteo card, NWS and Environment Canada alerts, flashing warnings, built-in BRB card, icon download |
| `start.sh` background managers (sponsor rotation, weather refresh, day/night) | `internal/overlays` | Done: same files and timings, runs inside `vantagecam run` |
| `overlay_layout.py` | `internal/layout` | Done |
| `sponsors.py`, `scenes.py`, `sun_times.py` | `internal/sponsors`, `internal/scenes`, `internal/sun` | Done (same `sponsors.json`, `sponsor_stats.json`, `scenes.json`, `sun_times.json`) |
| `lake_facts.py`, `chat_game.py` | `internal/lakefacts` (one package; `chat.go` is the game) | Done: same files (`lake_facts*.json`, `facts_overlay.png`), Gemini with search grounding, fact-check, cost caps, card and leaderboard, chat game across every live broadcast's chat |
| `admin_api.py`, `audio_api.py` (serve `admin_ui.html` unchanged) | `internal/admin` (`audio.go` is the audio API), `webui.go` (page built into the binary; `/admin_ui.html` still wins when present) | Done: every route, same JSON (checked side by side against the Python server on one config folder), preview FFmpeg and MJPEG stream, bus stills, uploads, secrets. Still to do: CPU, memory and load figures on Windows (Linux reads `/proc`) |
| `ha_bridge.py`, `mqtt_bridge.py`, `presence_rules.py`, `scene_schedule.py` | `internal/homeassistant`, `internal/mqtt`, `internal/presence`, `internal/schedule` | Done: same files (`scene_schedule.json`, `presence_rules.json`, `presence_runtime.json`, `ha_state.json`, `ha_status.json`), same MQTT topics, discovery and node id; HA websocket with REST polling fallback; all supervised inside `vantagecam run` |
| Vertical 9:16 stream (`start.sh` "VERTICAL 9:16", `vertical_stream.py`, vertical relay in `relays.py`, two-room chat in `chat_game.py`) | `internal/pipeline`, `internal/engine`, `internal/relays`, `internal/secrets`, `internal/vertical` | Partly done: settings and status files, `youtube_vertical_key`, `/api/vertical`, snapshot `live_broadcasts`, main broadcast picked by our key's stream (never the vertical one), the vertical broadcast in the snapshot with per-broadcast visibility and "follows the primary", two-room chat game. Still to do: the 9:16 encoder branch, vertical relay path and destination, watchdog keeping every live broadcast public ([issue #13](https://github.com/McGeaverBeaver/VantageCamLive/issues/13)) |
| GPU decoder guard (`decode_guard.py`, `start.sh` "GPU DECODE GUARD": BRB screen and a GPU test when the hardware decoder fails on every picture, CPU decode on a failed test or a second fault in 15 minutes) | `internal/engine` | Not started |
| Weather-alert titles (`alert_titles.py`, `alerts_state.json` written by `weather.py`, `youtube_api.set_title`, `/api/titles`; files `alert_titles.json`, `alert_titles_state.json`) | `internal/weather`, `internal/youtube`, `internal/admin` | Not started. The page says so when `/api/titles` is missing |
| Sunrise broadcast rollover (`broadcast_rollover.py`, `youtube_api.delete_broadcast` / `copy_video_details`, `alert_titles.handover`, the watchdog's `rollover_hold` check, `/api/rollover`, `/api/rollover/now`; files `broadcast_rollover.json`, `broadcast_rollover_state.json`) | `internal/youtube`, `internal/watchdog`, `internal/admin` | Not started. The page says so when `/api/rollover` is missing |
| Vertical broadcast recovery (`vertical_rescue.py`, a watchdog thread: Go Live or create when YouTube receives the 9:16 stream but no broadcast is live; `youtube_api.set_auto_stop`; `/api/youtube/vertical/start`) | `internal/watchdog`, `internal/youtube`, `internal/admin` | Not started |
| Snapshot link (`public_snapshot.py`: its own listener on port 9997 serving only `/snapshot.jpg`; `/api/snapshot`, `/api/snapshot/frame`, `/api/snapshot/mark`; the label (text or sponsor logo, placed by dragging) is drawn with Pillow on a kept clean frame; file `public_snapshot.json`) | `internal/admin` or a new package | Not started. The page says so when `/api/snapshot` is missing |
| `!links` chat command (`chat_game.py` "Chat command", `links_*` keys in `lake_facts.json`) | `internal/lakefacts` | Not started. Go must keep the `links_*` keys when it saves the settings file |
| Windows service, app window, firewall, setup wizard, installer | `internal/winsvc`, `internal/winfw`, `internal/settings`, `internal/logfile`, `internal/setup`, `internal/admin/setup.go` + `setup.html`, `cmd/vantagecam` (`service`, `firewall`, `window`, `tray`), `installer/`, `.github/workflows/windows-build.yml` | Built, not yet tried on a real PC: service (auto start, restarts itself, logs to `vantagecam.log`), firewall rule group, `settings.env`, app window (WebView2), tray, setup wizard at `/setup` (login, ONVIF camera search and stream lookup, brand templates, camera test with a snapshot, YouTube reachability, encoder speed test, network choice with firewall rules and UPnP port forward, place search for weather and sunrise, keys), failed-login lockout, Inno Setup installer (bundles FFmpeg, MediaMTX, WebView2 bootstrapper) built and install-tested on a Windows runner. Still to do: CPU/memory figures on Windows, HTTPS for the home-network/internet choices |
| Linux install (Raspberry Pi and PCs) | `install.sh`, `.github/workflows/linux-build.yml`, `internal/admin/setupcode.go`, `cmd/vantagecam/setuplink.go` | Built, CI-tested on x86-64 and arm64 runners, not yet tried on a real Pi: one-command installer, systemd service, port 80 via a capability, LAN access by default, setup code so a phone can run the first-start wizard. See [linux-install.md](linux-install.md) |
| Docker image on the Go build | `Dockerfile` | Last step |

## Windows notes

- Build: the `Windows installer` workflow builds `vantagecam.exe` (console:
  CLI and service) and `vantagecam-app.exe` (same code, no console window:
  app window and tray), adds FFmpeg (gyan.dev essentials), MediaMTX and the
  WebView2 bootstrapper, runs Inno Setup (`installer/vantagecam.iss`), then
  installs it on the runner, checks the service and the wizard answer, and
  uninstalls. Pushes to main keep the installer as a workflow artifact; a
  `v*` tag attaches it to that release.
- FFmpeg: the installer ships one fixed version (`FFMPEG_VERSION` in the
  workflow), never "the newest". A build made the day FFmpeg 9.1 came out
  could not stream, because FFmpeg 9 refuses `-thread_queue_size` before an
  input. The workflow now runs the end-to-end stream test with the bundled
  programs, and the engine asks FFmpeg at start whether it takes that option
  (`Engine.checkFFmpeg`) and leaves it out otherwise. To move to a newer
  FFmpeg, use "Run workflow" with the version to try first.
- Install: program in `C:\Program Files\VantageCam Live`, data in
  `%ProgramData%\VantageCamLive` (kept on uninstall unless you say otherwise),
  service "VantageCam Live", Start menu shortcuts for the app window and the
  setup wizard, optional tray icon at sign-in. Upgrades stop the service, keep
  the data and the firewall choice.

- Settings: Docker reads environment variables; Windows reads the same names
  from `settings.env` in the data folder (the setup wizard writes it). A real
  environment variable still wins. Secrets never go in that file.
- Encoder choice: YouTube > Main stream > What makes the video in the admin page
  (`GET`/`POST /api/encoder`, `POST /api/encoder/test`, in
  `internal/admin/encoder.go`). It saves `ENCODER_PRIORITY` to `settings.env`
  and the engine switches at its next launch, no service restart. Where the
  real environment sets `ENCODER_PRIORITY` (a Docker variable), the page says
  that variable wins at the next start.
- File mode bits do not protect files on Windows. The installer lets ordinary
  users read the data folder (settings, logs) but not write it, and
  `secrets.json` always gets its own protected access list: SYSTEM,
  Administrators and the file's owner only.
- Windows defaults to "this PC only": the admin page listens on 127.0.0.1 and
  the audio API on 127.0.0.1:9998 unless `ADMIN_BIND` / `AUDIO_API_BIND` say
  otherwise. Opening it to the home network or the internet also adds rules
  to the "VantageCam Live" firewall group (`vantagecam firewall apply lan`).
- First start on Windows: no admin password is generated. Opening the admin
  page on the PC itself (127.0.0.1 or localhost) goes to the setup wizard,
  which creates the login; from any other machine the page stays locked until
  then. After that the wizard needs the login like every other page.
  `SETUP_WIZARD=true` turns the wizard on elsewhere (it is off in Docker).
- Login page and sessions (`internal/admin/auth.go`, same rules and same
  `admin_sessions.json` as `admin_auth.py`): no Basic-auth popup, HttpOnly
  SameSite=Strict session cookie, CSRF token on POSTs, cross-site requests
  refused, ten wrong logins from one address within ten minutes block that
  address for ten minutes. Creating the login in the setup wizard logs that
  browser in. `DISABLE_LOGIN=true` (environment or `settings.env`) is the only
  way to turn the login off.
- Encoders on Windows: NVIDIA NVENC, Intel Quick Sync (via Direct3D 11, needed
  inside a service), AMD AMF, CPU x264. Plan: `https://claude.ai/artifact/DajgffdEN7QMfqWpPNQpwY`.
