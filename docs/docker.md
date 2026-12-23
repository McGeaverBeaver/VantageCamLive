# Docker and Unraid

Everything about running VantageCam Live from the Docker image: quick start, Compose
examples, keys and passwords, every setting, the admin page's API and troubleshooting.
For what the app does, see the [README](../README.md). Other guides: [docs](README.md).

The Docker image is the most complete version of VantageCam Live and the one that has
been streaming around the clock. It runs on x86-64 (with Intel Quick Sync / VAAPI
hardware encoding) and arm64 (CPU encoding).

## Contents

- [Getting Started](#getting-started)
- [Docker Compose](#docker-compose)
- [Secrets](#secrets)
- [Admin WebUI & Stream Preview](#admin-webui--stream-preview)
- [Scenes and the timetable](#scenes-and-the-timetable)
- [Vertical 9:16 stream](#vertical-916-stream)
- [Direct-to-YouTube Mode](#direct-to-youtube-mode)
- [Fallback Mode (BRB Screen)](#fallback-mode-brb-screen)
- [Self-Healing Watchdog](#self-healing-watchdog)
- [Discord Notifications](#discord-notifications)
- [YouTube API Setup Guide](#youtube-api-setup-guide)
- [Home Assistant](#home-assistant)
- [Alert System](#alert-system)
- [Sponsor Management](#sponsor-management)
- [Advanced Configuration](#advanced-configuration)
- [Audio Control API](#audio-control-api)
- [Stream Won't Start?](#stream-wont-start)
- [Troubleshooting](#troubleshooting)
- [Building the Image](#building-the-image)

---

## Getting Started

### Prerequisites

- Docker installed on your system
- RTSP camera feed URL
- YouTube stream key (for YouTube streaming)

### Folder Structure

Create a folder on your host for persistent data. The container auto-creates subfolders:

```
/config/
├── ads/
│   ├── topleft/
│   │   ├── DAY/            # Daytime sponsor logos
│   │   └── NIGHT/          # Nighttime sponsor logos
│   ├── topright/
│   │   ├── DAY/
│   │   └── NIGHT/
│   ├── sponsors.json       # Run windows per logo (set in the WebUI)
│   └── sponsor_stats.json  # Impression + airtime counters
├── music/               # MP3 files for music streaming mode
├── weather_icons/       # Auto-downloaded weather icons
├── watchdog.log         # Self-healing activity log
├── secrets.json         # Credentials (chmod 600) - see "Secrets"; never in logs or the WebUI
├── ffmpeg.log           # FFmpeg stderr, credentials redacted (viewable in the WebUI)
├── events.jsonl         # Event timeline, self-trimming
├── watchdog_state.json  # Persistent watchdog state
├── overlay_layout.json  # Overlay positions saved from the WebUI
├── sun_times.json       # Cached sunrise/sunset for today
├── day_night            # Resolved "DAY" or "NIGHT"
├── audio_mode           # Current audio: "muted", "unmuted", or "music"
├── stream_mode          # Current mode: "normal" or "fallback"
└── stream_paused        # Present only while the broadcast is stopped from the WebUI
```

> Delete `stream_paused` (or press **Start streaming**) to resume a broadcast that was
> stopped from the dashboard — the stop is deliberately persistent across restarts.

### Quick Start (Unraid)

1. Copy `my-VantageCamLive.xml` to `/boot/config/plugins/dockerMan/templates-user/`
2. Navigate to **Docker** → **Add Container**
3. Select **VantageCamLive** from the Template dropdown
4. Configure the non-secret variables and click **Apply** — leave the camera URL without
   credentials (or empty) and the stream key empty
5. Open the WebUI (`http://<host>:9999/`) → **Settings → Keys & passwords** and enter the camera URL
   with credentials and the stream key (see [Secrets](#secrets)). On the first start the
   container generates an admin password into `secrets.json`; read it on the host with
   `cat /mnt/user/appdata/vantagecam/secrets.json`, log in, and change it in the same panel.
   (Or create `secrets.json` yourself before the first start, as shown in [Secrets](#secrets).)

---

## Docker Compose

### Hardware Encoding (Intel QuickSync)

```yaml
version: "3"
services:
  vantagecam:
    image: ghcr.io/mcgeaverbeaver/vantagecamlive:latest
    container_name: vantagecam
    devices:
      - /dev/dri:/dev/dri  # Intel QuickSync
    environment:
      # === USER PERMISSIONS (Unraid) ===
      - PUID=99
      - PGID=100
      
      # === REQUIRED ===
      # Camera URL, stream key, admin password and every other credential go in
      # Docker secrets or /config/secrets.json - never here (see "Secrets").
      - ADMIN_USER=admin
      
      # === WEATHER & LOCATION ===
      - WEATHER_LAT=40.7128
      - WEATHER_LON=-74.0060
      - WEATHER_LOCATION=My City
      - WEATHER_TIMEZONE=America/New_York
      - CAMERA_HEADING=E
      
      # === YOUTUBE ===
      - YOUTUBE_URL=rtmp://a.rtmp.youtube.com/live2   # key: secret youtube_key
      - YOUTUBE_WIDTH=2560
      - YOUTUBE_HEIGHT=1440
      - SCALING_MODE=fill
      
      # === FALLBACK MODE ===
      - FALLBACK_ENABLED=true
      
      # === SELF-HEALING (Recommended) ===
      - WATCHDOG_ENABLED=true
      - WATCHDOG_STATUS_URL=https://yourdomain.com/youtube_status.php
      - WATCHDOG_STARTUP_DELAY=180
      - WATCHDOG_RTSP_CHECK=true
      
      # === DISCORD ALERTS (Optional, webhook URL: secret discord_webhook_url) ===
      - DISCORD_USER_ID=123456789012345678
      
      # === YOUTUBE API (Optional - for auto-PUBLIC, visibility control, viewer count) ===
      # - YOUTUBE_CLIENT_ID=xxxxx.apps.googleusercontent.com
      # (client secret + refresh token: secrets youtube_client_secret / youtube_refresh_token)

      # === ADMIN WEBUI (dashboard + preview, port 9999) ===
      - ADMIN_WEBUI_ENABLED=true
      # - PREVIEW_LOW_CPU=false   # true = keyframes only, big CPU saving on 4K cams

      # === DAY / NIGHT SWITCHING ===
      # "sun" (default) follows real sunrise/sunset for WEATHER_LAT/LON;
      # "clock" keeps the fixed DAY_START_HOUR/DAY_END_HOUR schedule.
      # - DAY_NIGHT_MODE=sun
      # - SUN_OFFSET_MINUTES=0

      # === SIMULCAST (Optional) ===
      # Complete URLs including each service's own key, stored as the secret
      # simulcast_urls. A failing destination can never take YouTube down with it.

      # === AUTOMATIC VISIBILITY (Optional, needs the YouTube API creds above) ===
      # Unlist the broadcast while the BRB screen is up, restore it on recovery.
      # - AUTO_VISIBILITY_ENABLED=true
      # - OUTAGE_VISIBILITY=unlisted
      # - HEALTHY_VISIBILITY=public

    volumes:
      - /mnt/user/appdata/vantagecam:/config
    ports:
      - 8554:8554  # RTSP (if ENABLE_LOCAL_STREAM=true)
      - 9998:9998  # Audio API
      - 9999:9999  # Admin WebUI (dashboard + stream preview)
    restart: unless-stopped
```

### Software Encoding (No GPU)

```yaml
version: "3"
services:
  vantagecam:
    image: ghcr.io/mcgeaverbeaver/vantagecamlive:latest
    container_name: vantagecam
    environment:
      - PUID=99
      - PGID=100
      - HARDWARE_ACCEL=false
      - SOFTWARE_PRESET=faster
      - SOFTWARE_CRF=23
      - ADMIN_USER=admin
      # secrets: as above
      # ... (same as above)
    volumes:
      - /mnt/user/appdata/vantagecam:/config
    ports:
      - 9998:9998  # Audio API
      - 9999:9999  # Admin WebUI
    restart: unless-stopped
```

> ⚠️ **Note:** Software encoding uses significantly more CPU. Expect 2-4 cores at moderate-high usage for 1440p.

---

## Secrets

### What counts as a secret

| Secret (store name) | Old variable | Used by | Applies |
|:--|:--|:--|:--|
| `rtsp_source` — camera URL **with** user/password | `RTSP_SOURCE` | MediaMTX camera relay only | next encoder start (automatic) |
| `youtube_key` | `YOUTUBE_KEY` | RTMP relay only | next encoder start (automatic) |
| `simulcast_urls` | `SIMULCAST_URLS` | RTMP relay only | next encoder start (automatic) |
| `admin_pass` | `ADMIN_PASS` | WebUI login, RTSP output (local-stream mode) | immediately |
| `youtube_client_secret`, `youtube_refresh_token` | `YOUTUBE_CLIENT_SECRET`, `YOUTUBE_REFRESH_TOKEN` | watchdog, WebUI YouTube panel | container restart |
| `ha_token` | `HA_TOKEN` | Home Assistant connector | container restart |
| `mqtt_pass` | `MQTT_PASS` | MQTT bridge | container restart |
| `audio_api_key` | `AUDIO_API_KEY` | Audio API (port 9998) | container restart |
| `discord_webhook_url` | `DISCORD_WEBHOOK_URL` | watchdog alerts | container restart |

A camera URL **without** credentials (`rtsp://192.168.1.50:554/stream`) is not a secret and
can stay in `RTSP_SOURCE`. `ADMIN_USER`, `YOUTUBE_URL` and `YOUTUBE_CLIENT_ID` are not
secrets either.

### Where to put them

Each secret is looked up in this order:

1. `<VARIABLE>_FILE` — path to a file holding the value (e.g. `YOUTUBE_KEY_FILE=/run/secrets/yt`)
2. `/run/secrets/<store name>` — a Docker / Compose secret (e.g. `/run/secrets/youtube_key`)
3. `/config/secrets.json` — the app's own store, `chmod 600`, edited from the WebUI
4. the plain variable — **legacy fallback only**; migrated into the store on startup

**Easiest (Unraid):** start the container, open the WebUI → **Settings → Keys & passwords**, and
press **Set** on each value. Or create the file yourself before the first start:

```bash
cat > /mnt/user/appdata/vantagecam/secrets.json <<'EOF'
{
  "version": 1,
  "secrets": {
    "rtsp_source": "rtsp://user:pass@192.168.1.50:554/stream",
    "youtube_key": "xxxx-xxxx-xxxx-xxxx",
    "admin_pass": "a-long-random-password"
  }
}
EOF
chmod 600 /mnt/user/appdata/vantagecam/secrets.json
chown 99:100 /mnt/user/appdata/vantagecam/secrets.json   # match PUID/PGID
```

**Compose with Docker secrets:**

```yaml
services:
  vantagecam:
    secrets: [rtsp_source, youtube_key, admin_pass]
secrets:
  rtsp_source: { file: ./secrets/rtsp_source }
  youtube_key: { file: ./secrets/youtube_key }
  admin_pass:  { file: ./secrets/admin_pass }
```

Without Swarm, Compose bind-mounts each file with its host owner and mode, so make it
readable by the container user: `chown 99:100 secrets/* && chmod 400 secrets/*` (match
PUID/PGID). A secret that comes from a Docker secret is shown as *read-only* in the WebUI —
replace the file instead.

### Migrating from environment variables

On startup, every secret still set as a container variable is copied into
`/config/secrets.json` and removed from the environment of every process in the container.
The log says what happened, without values:

```
[Secrets] Migrated YOUTUBE_KEY from the container environment into the secrets store.
[Secrets] WARNING: these secrets are still set as container variables and stay visible in
          'docker inspect' and the Unraid template until you remove them: RTSP_SOURCE, YOUTUBE_KEY
```

The container cannot delete its own variables, so **finish the migration yourself**: edit the
container in Unraid, clear `RTSP_SOURCE` (or replace it with the URL *without* credentials),
`YOUTUBE_KEY`, `ADMIN_PASS` and any other secret field, and click Apply. A value you later
change in the template *is* taken over again on the next start; an unchanged leftover never
overrides a value you replaced in the WebUI. Log and state files under `/config` written by
older versions are scrubbed on startup.

### How credentials stay out of argv (design note)

Requirement: nothing that lists processes may see a credential. Options considered when this was
designed (the image then bundled FFmpeg 6.1):

- **(a) FFmpeg's `-/option file` syntax** — does not exist before FFmpeg 7.0 (6.1 answers
  `Unrecognized option '/i'`), and even in 7.x it cannot carry the *output* URL, which is a
  positional argument, not an option. Rejected.
- **(b) In-process libav (PyAV)** — would mean re-implementing the whole pipeline (VAAPI
  device + `hwupload`, the concat-looped overlay inputs, the `tee` fan-out, `-progress`,
  three audio modes, the BRB encoder) against Python bindings with no VAAPI story on Alpine.
  Too much regression risk for a 24/7 broadcaster. Rejected.
- **(c) Local relays — chosen.**
  - *Camera:* **MediaMTX** (already in the image) pulls the camera with the credentials from
    its own config file (`/tmp/vantagecam/mediamtx.yml`, `chmod 600`, never under
    `/config`) and re-serves it at `rtsp://127.0.0.1:8554/cam`, readable without a password
    from loopback only. MediaMTX pulls in-process (Go): no child process, so the URL never
    reappears in an argv. Its API is disabled because it would hand the source URL to any
    local caller.
  - *Output:* **`rtmp_relay.py`** listens on `127.0.0.1:19350+` and forwards each FFmpeg
    session to the real ingest (RTMP or RTMPS with certificate verification), rewriting the
    application, `tcUrl` and stream name of the RTMP command messages in memory. Everything
    else, including the ingest's answers, passes through unchanged. A plain restream server
    (nginx-rtmp, or MediaMTX plus a forwarding FFmpeg) was rejected: it would accept the
    publish locally and hide a rejected key or an unreachable ingest from the supervisor,
    and the forwarding child process would put the key straight back into argv. With the
    relay, a revoked key or a dead ingest still makes FFmpeg fail exactly as before, so the
    output-side diagnosis, backoff and watchdog keep working.
  - The relay only accepts a publish that carries this boot's random token. The token
    appears in FFmpeg's argv, but it is not a credential: it works only from inside the
    container's loopback, and changes on every start.

VAAPI H.264, the overlay graph, 2560×1440, bitrate/GOP/keyframe settings, audio modes,
simulcast, the BRB screen, auto-restart and reconnect are unchanged: FFmpeg runs the same
command as before, with the two loopback URLs in place of the real ones.

Extra variables: `CAMERA_RELAY=auto|false` (`false` lets FFmpeg read a camera URL directly,
only honoured when it has no credentials), `RTMP_TLS_VERIFY=true|false` (verify the RTMPS
ingest certificate, default `true`), `RTMP_RELAY_PORT_BASE` (default `19350`).

### Verifying it

`tests/acceptance_host.sh` runs the acceptance checks on the Unraid host while streaming:
`ps auxww`, every `/proc/*/cmdline`, `docker logs`, every file under `/config`,
`docker inspect`, the config/status/secrets/log API responses, and the `chmod 600` on
`secrets.json`. It asks for the secret values without echoing them and never puts them on a
command line. Unit tests: `python3 -m unittest discover -s tests`.

Manual checklist:

- [ ] While streaming: `ps auxww | grep -Ei 'rtsp|rtmp|live2'` shows only `127.0.0.1` URLs.
- [ ] `for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline 2>/dev/null; echo; done | grep -Ei 'live2/|:.*@'` shows nothing from VantageCam.
- [ ] `docker logs VantageCamLive` and `/config/*` contain no secret, also after a forced
      failure (Settings → Keys & passwords: replace the camera URL with a wrong IP, then the key with
      a revoked one; put the real values back afterwards).
- [ ] `docker inspect VantageCamLive` shows no secret (after removing the template variables).
- [ ] `/api/config`, `/api/status`, `/api/secrets` show masked values only.
- [ ] The stream reaches YouTube and recovers after unplugging the camera.

---

## Admin WebUI & Stream Preview

Open `http://<host>:9999/` and log in on the login page with `ADMIN_USER` / `ADMIN_PASS`.

> 🔒 The WebUI **refuses all requests** until `ADMIN_PASS` is set to something
> other than the shipped defaults. Keep port 9999 on your LAN — don't port-forward
> it to the internet (put it behind a reverse proxy with TLS if you need remote access).

**How the login works**

- A login page (`/login`), not the browser's popup. "Keep me signed in on this device"
  keeps you in for up to 30 days; otherwise the login ends when the browser closes,
  after 12 hours without use, or 24 hours at most. **Log out** is at the top right.
- Each login gets a fresh random session (256-bit) in an `HttpOnly`, `SameSite=Strict`
  cookie (`Secure` behind an HTTPS reverse proxy that sends `X-Forwarded-Proto`).
  Only a hash of it is stored (`/config/admin_sessions.json`), so sessions survive a
  restart but the file cannot be used to log in.
- Every change (POST) needs the page's CSRF token and must come from the admin page
  itself; requests made by other websites are refused.
- 10 wrong logins from one address within 10 minutes lock that address out for 10 minutes.
- Changing the password (or the user name) logs out every other device at once.
- Scripts can still send HTTP Basic credentials (`curl -u admin:…`); they share the
  lockout, and no browser popup is ever shown.
- `DISABLE_LOGIN=true` is the **only** way to switch the login off (for example
  behind a reverse proxy that does its own login). The page then shows a red
  **Login off** badge and the log warns at every start.

### The Pages

| Page | What it's for |
|:-----|:--------------|
| **Dashboard** | Two monitors side by side &mdash; **Live Preview** (what the encoder is composing) and **On YouTube** (what viewers actually receive) &mdash; then broadcast controls and health: sparklines, camera, watchdog, system and the event timeline |
| **Overlay Layout** | Drag and resize the sponsor and weather overlays on a scale model of the frame, then save (and optionally apply, which restarts the encoder) |
| **Sponsors** | Upload, preview and delete logos per slot and Day/Night mode |
| **Schedule & Airtime** | Run windows per logo, impression and airtime totals, CSV export, and which set is airing right now |
| **Weather & Alerts** | The rendered overlay PNGs straight from disk, plus an on-demand regenerate |
| **Lake Facts & Trivia** | Lake name, Gemini API key, model, topics, timing, the saved library (delete anything you don't like), and spending: tokens, searches and cost per day with daily and lifetime limits |
| **Audio** | Mute / camera audio / music playlist |
| **Diagnostics** | Ingest connection probe (DNS → TCP → TLS), stream-key sanity check, restart and retry-now controls |
| **Logs** | Tail `watchdog`, `ffmpeg` and `weather` logs with the stream key scrubbed out |
| **Settings** | The effective configuration as the container actually sees it |

### Broadcast Controls

- **Start / Stop streaming** — Stop writes `/config/stream_paused`, which the supervisor,
  the watchdog and the Docker healthcheck all honour, so nothing respawns the encoder
  behind your back and the container is not marked unhealthy. It persists across restarts.
- **Visibility** — flip the live broadcast between Public / Unlisted / Private (needs the
  YouTube API credentials).
- **Restart** — bounce the encoder without touching the broadcast.
- **Retry now** — cancel a pending backoff (the watchdog's hold *and* the supervisor's own
  startup/output backoff) instead of waiting out the delay. Pressing **Start** while the encoder
  is between attempts does the same thing.
- Live **viewer count** and broadcast title, polled slowly to respect the API quota.

### Reading the Broadcast page

The page answers one question first, in plain words, in a coloured banner at the top:

| Banner | Means |
|:-------|:------|
| 🟢 **Viewers are watching the camera** | Everything is live |
| 🟠 **Viewers are seeing “&lt;scene name&gt;”, not the camera** | You put a card up by hand; press **Show the camera** to go back |
| 🟠 **Viewers are seeing the camera-failure scene** | The camera stopped responding; it returns by itself |
| 🔴 **Off air** | Nothing is reaching YouTube at all, whatever the monitors show |

The header pill is the same fact in one word: **CAMERA**, **AWAY CARD** or **OFF AIR**.

> **Program never shows something that is not on air.** The moving picture comes from the
> Dashboard preview, but only when that preview is set to *Auto* &mdash; the one mode that
> carries the scene layer. Set it to *Camera only* and Program falls back to a still of the
> real output rather than captioning a camera picture with the name of the card on air.

### The Two Dashboard Monitors

**Live Preview** is the source side: a low-FPS pipeline composing the same overlays as the
broadcast, so you see what is being encoded right now.

**On YouTube** is the destination side: the real broadcast, embedded from YouTube, so you can
confirm what viewers are actually receiving. It needs the YouTube API credentials to find the
video, and it is **not loaded automatically** &mdash; press **Watch here**, because it pulls
the full stream over your connection and you rarely want that on a phone.

The preview source selector matters when a scene is on air:

| Source | Shows |
|:-------|:------|
| **Auto (what's on air)** | Mirrors the broadcast, including any away card covering the camera |
| **Camera only** | The camera itself, ignoring the scene layer &mdash; use this to check the camera *while* an away card is on air |

> **The Preview bus does not open its own camera connection.** The running preview publishes a
> clean camera frame alongside its composed one, from the same decode. Cameras that cap
> concurrent RTSP sessions were refusing a third connection (broadcast + preview + snapshot),
> which showed up as "camera unreachable" on a camera that was streaming perfectly.

> If an away card is on air, the Auto preview shows that card, not the camera. That is correct
> &mdash; it is what viewers see &mdash; and the preview says so underneath rather than leaving
> you wondering whether the camera has died.

### Live Preview

The preview spawns a **separate low-FPS FFmpeg pipeline** that composes the same
overlay playlists as the broadcast (sponsors top-left/top-right, weather
bottom-right, identical scaling) and serves it as MJPEG to your browser.

- The broadcast pipeline is **never touched** — start/stop the preview freely
- Auto-stops after `PREVIEW_IDLE_TIMEOUT` seconds with no viewers (default 120)
- **Auto source** mirrors the broadcast: shows the BRB screen when in fallback mode
- Preview the **BRB screen** on demand to check your fallback branding before an outage happens
- Works even before `YOUTUBE_KEY` is set — dial in your overlays *before* you go live

| Variable | Default | Description |
|:---------|:--------|:------------|
| `ADMIN_WEBUI_ENABLED` | `true` | Enable the dashboard |
| `ADMIN_PORT` | `9999` | Dashboard port |
| `PREVIEW_FPS` | `5` | Preview frame rate (1–15) |
| `PREVIEW_WIDTH` | `960` | Preview width in pixels |
| `PREVIEW_QUALITY` | `6` | MJPEG quality (2 best – 31 worst) |
| `PREVIEW_IDLE_TIMEOUT` | `120` | Seconds without viewers before auto-stop |
| `PREVIEW_LOW_CPU` | `false` | Decode keyframes only (~1 fps, big CPU saving on 4K cams) |

### API Endpoints (all need the login: the session cookie plus `X-CSRF-Token` on POSTs, or HTTP Basic for scripts)

| Endpoint | Method | Description |
|:---------|:-------|:------------|
| `/api/health` | GET | Liveness probe (no auth) |
| `/login` | GET | Login page (no auth) |
| `/api/auth/login` | POST | `{"user","password","remember"}` as JSON — starts a session |
| `/api/auth/logout` | POST | Ends this session |
| `/api/auth/session` | GET | Who is logged in, and whether the login is off |
| `/api/status` | GET | Full status JSON (stream, camera, audio, watchdog, day/night, preview, system) |
| `/api/config` | GET | Effective configuration as the container sees it |
| `/api/secrets` | GET | Every secret's name, source and **masked** form — values are never returned |
| `/api/secrets` | POST | `{"name":"youtube_key","value":"..."}` (`Content-Type: application/json` only) — replace a secret; `""` clears it |
| `/api/preview/start?source=auto\|camera\|brb` | POST | Start the preview pipeline |
| `/api/preview/stop` | POST | Stop it (frees the CPU immediately) |
| `/api/preview/stream` | GET | MJPEG stream |
| `/api/preview/snapshot` | GET | Single JPEG frame |
| `/api/audio/{mute,unmute,music,toggle}` | POST | Audio control |
| `/api/stream/restart` | POST | Restart the broadcast FFmpeg |
| `/api/weather/refresh` | POST | Regenerate the weather overlay now |
| `/api/ads` / `/api/ads/upload` / `/api/ads/delete` | GET/POST | Sponsor logo management |
| `/api/ads/image?slot=&mode=&name=` | GET | One sponsor logo (thumbnails in the UI) |
| `/api/logs?name=watchdog\|ffmpeg\|weather` | GET | Tail logs |
| `/api/overlay/{weather,tl,tr,fallback,facts}` | GET | Current overlay PNGs (zero CPU) |
| `/api/layout` | GET/POST | Overlay positions (`?apply=true` also restarts the encoder) |
| `/api/vertical` | GET/POST | Vertical 9:16 stream settings and live status (`?apply=true` also restarts the encoder) |
| `/api/facts` | GET | Lake Facts settings, library, usage and cost |
| `/api/facts/settings` | POST | Save Lake Facts settings (`?apply=true` restarts the encoder when the card is switched on/off) |
| `/api/facts/leaderboard-reset` / `/api/facts/player-hide?id=&hidden=1` | POST | Reset the chat-game leaderboard; hide or unhide one player |
| `/api/facts/{generate,next,clear,reset-total}` / `/api/facts/delete?id=` | POST | Generate a batch now, skip to the next card, clear the library, reset the lifetime spend counter, delete one item |
| `/api/layout/reset` | POST | Restore default corner positions |
| `/api/ingest/check` | POST | DNS → TCP → TLS probe of the configured ingest |
| `/api/stream/start` \| `/api/stream/stop` | POST | Start/stop broadcasting (persists across restarts) |
| `/api/stream/retry-now` | POST | Cancel a pending watchdog backoff |
| `/api/youtube/broadcast` | GET | Current broadcast: title, visibility, viewers |
| `/api/youtube/privacy` | POST | `{"privacy":"public\|unlisted\|private", "target":"primary\|vertical"}` (target defaults to primary) |
| `/api/events?limit=N` | GET | Event timeline (newest first, max 500) |
| `/api/metrics/history` | GET | Bitrate/FPS/speed samples for the sparklines |
| `/api/sponsors?days=N` | GET | Per-logo schedule, impressions and airtime |
| `/api/sponsors/report.csv?days=N` | GET | The same report as a CSV download |
| `/api/sponsors/schedule` | POST | Set a logo's enable flag, run dates and note |
| `/api/scenes` | GET | Scene library plus the program/preview bus state |
| `/api/scenes/save` | POST | Create or update a scene (re-renders its card) |
| `/api/scenes/delete` | POST | Delete a scene (refused while it is on air) |
| `/api/scenes/away` \| `/api/scenes/fallback` | POST | Assign the away / camera-failure roles |
| `/api/scenes/background` | POST | Upload a background image for scenes |
| `/api/scenes/card?id=` | GET | A scene's rendered 2560×1440 card |
| `/api/program` | POST | Take to air: `live`, `away`, `toggle`, or a scene id |
| `/api/program/preview` | POST | Line a source up on the Preview bus |
| `/api/program/still?bus=pgm\|pvw` | GET | Composited still of either bus |
| `/api/schedule` | GET | Schedule rules plus computed next-fire times |
| `/api/schedule` | POST | Save the schedule (`{enabled, apply_on_start, rules}`) |
| `/api/ha` | GET | Home Assistant link status, people/gate entities, presence rules with live state |
| `/api/ha/rules` | POST | Save presence rules (`{enabled, rules}`) — applied immediately |
| `/api/ha/test` | POST | Check the HA URL and token |
| `/api/titles` | GET \| POST | Weather-alert titles: settings (`enabled`, `default_title`, `template`, `vertical_default_title`, `kinds`) and what is in force |
| `/api/rollover` | GET \| POST | Sunrise broadcast rollover: settings (`main_enabled`, `vertical_enabled`, `minutes_before`, `main_last`, `on_alert`), next sunrise and rollover time, last result per stream |
| `/api/rollover/now` | POST | Roll one stream over now: `{"stream": "main" \| "vertical"}` |
| `/api/snapshot` | GET \| POST | Snapshot link: settings (`enabled`, `interval_minutes`, `mark` = `none` \| `text` \| `logo`, `label`, `logo`, `mark_x`, `mark_y`, `mark_size`), the sponsor logos to choose from, and status |
| `/api/snapshot/image` | GET | The picture the snapshot link is serving |
| `/api/snapshot/frame` | GET | The camera frame without the label, for the placement preview |
| `/api/snapshot/mark` | POST | The label as it would be drawn with settings that are not saved yet (PNG, base64, with its size) |

The snapshot link itself is **not** part of this API: it is a separate listener on port 9997
(`PUBLIC_SNAPSHOT_PORT`) that answers `GET /snapshot.jpg` and nothing else, and only while it is
switched on. To put it on the internet, publish that port (or a reverse-proxy path to it), never
port 9999.

---

## Scenes and the timetable

A scene is a full-screen picture you can put on air in place of the camera: a lunch break,
a private event, the off-season. Scenes are made and edited in the admin page (**On Air →
Scenes**): headline, subtitle, colours, an optional background image, and whether to show
the location and clock. Two scenes carry roles you assign:

| Role | When it airs |
|:-----|:-------------|
| **Away scene** | What the Away button and the MQTT / Home Assistant switch put on air |
| **Camera-failure scene** | What viewers see automatically when the camera picture cannot be used |

**Switching never restarts the stream.** The pipeline carries a full-frame scene layer that
is transparent while the camera is live:

```
camera ──▶ [scene layer] ──▶ sponsors ──▶ weather ──▶ encoder ──▶ YouTube
                 ▲
        swapped atomically when a scene is shown
```

Showing a scene swaps one PNG on disk. FFmpeg keeps running, the connection to YouTube stays
up, and the change lands in about a second. Sponsors and weather keep running over a scene,
so airtime keeps counting. While a scene is on air a camera blip does not restart anything,
because viewers are looking at the scene either way.

### Timetable

Scenes can go on air by themselves, at a clock time or at real sunrise and sunset for your
coordinates (**On Air → Automatic**). For example:

> at **sunset**, show **Closed For The Evening** · at **sunrise −15 min**, show **Camera**

It is off by default. Each rule has a time (sunrise or sunset with an optional offset in
minutes, or a fixed clock time), the scene to show (**Camera** counts as a scene) and the
days of the week it applies to.

- **Rules fire once, at their moment.** If a sunset rule shows your away scene and you bring
  the camera back by hand ten minutes later, the timetable leaves you alone until its next
  rule.
- **A failed sunrise lookup does not skip the rule.** The last known times are used, with a
  warning.
- **"Restore state after a restart"** (on by default) puts the air back where the timetable
  says it belongs after a container restart.

The timetable needs no environment variables and is stored in `/config/scene_schedule.json`.

---

## Vertical 9:16 stream

A second YouTube broadcast for phones, alongside the 16:9 one (**YouTube → Vertical
stream**). Off by default. When on, the encoder splits the composited 2560x1440 picture: the
16:9 output is unchanged, and a second branch takes the centre 9:16 (`crop=810:1440:875:0`,
the same region the layout editor's phone guide shows), scales it to 1080x1920 (or leaves it
at 810x1440) and encodes it with the same encoder (VAAPI or x264) at its own bitrate. The
sound is the same.

- **Its own broadcast:** create a second stream key in YouTube Studio and paste it in the panel
  (stored as the secret `youtube_vertical_key`, masked like the main key).
- **Can't take the 16:9 stream down:** the 9:16 encode goes to a loopback-only MediaMTX path,
  and a separate forwarder copies it (no re-encode) to the vertical ingest with its own retry
  and backoff. If the encoder ever refuses to start with the 9:16 output, it starts without it
  and the panel says so until you press Save & update the stream now again.
- **Live status** in the panel (Streaming / Waiting / Retrying ...), and in the event timeline.
- **YouTube → Broadcasts** shows both broadcasts side by side, each read from YouTube on its
  own (live / upcoming, viewers, visibility, YouTube's ingest health for its key), with a link
  to the watch page and a player to preview it. Each has its own Public / Unlisted / Private
  buttons.
- **Vertical follows the primary's visibility** (on by default, a switch on the Broadcasts
  page): YouTube often creates the second broadcast unlisted; whenever the two differ, the
  vertical one is set to match the primary, including after the watchdog's outage visibility.
- **Trivia chat game:** with two broadcasts there are two chats. The game reads answers from
  every live broadcast's chat (a viewer in both counts once) and posts the result in each chat
  where somebody answered. A chat YouTube reports no viewers for is skipped, to save quota. An
  extra broadcast can also be named by video ID (Lake Facts → Chat game).
- Needs direct-to-YouTube mode (`ENABLE_LOCAL_STREAM=false`).
- With `SCALING_MODE=fit` and a wide camera, the 9:16 frame shows the camera band with your
  overlays above and below it; keep what matters inside the guide's undimmed middle.
- **Automatic recovery:** when YouTube is receiving the vertical stream but has not started
  its broadcast ("Preparing stream" after a quick reconnect or an update), Go Live is pressed
  for it after two minutes, or a broadcast is created when there is none, and it is set to
  keep running through short interruptions. The Broadcasts page says what is wrong and has a
  **Start it now** button. The main broadcast is never touched.

---

## Direct-to-YouTube Mode

When streaming only to YouTube (no local preview), the container uses an optimized single-pipeline:

| Mode | Architecture | When Active |
|:-----|:-------------|:------------|
| **Direct** | Camera → FFmpeg → YouTube | `YOUTUBE_KEY` set + `ENABLE_LOCAL_STREAM=false` |
| **MediaMTX** | Camera → FFmpeg → RTSP → FFmpeg → YouTube | `ENABLE_LOCAL_STREAM=true` |

**Benefits of Direct mode:**
- ~400MB less RAM
- 1-2 fewer CPU cores
- Lower latency

---

## Fallback Mode (BRB Screen)

> **If the camera fails, the Technical Difficulties card goes on air by itself.** No action
> needed and no configuration to enable &mdash; that is the default behaviour whenever the
> camera is the source. The card is the scene nominated as **"Use for camera failure"** in
> **Broadcast → Scenes**, so you can restyle it like any other scene. The one deliberate
> exception: if you have already taken an away card to air by hand, a camera blip does *not*
> churn the encoder, because viewers are looking at a card either way.


When enabled, VantageCam automatically shows a **"We'll Be Right Back"** screen when your camera's RTSP stream becomes unavailable. This keeps your YouTube stream alive instead of going offline.

> ℹ️ Fallback mode applies to **Direct-to-YouTube mode** (`ENABLE_LOCAL_STREAM=false`).
> In MediaMTX mode, a camera outage stops the local RTSP feed and the YouTube leg
> retries until the camera returns.

### How It Works

```
┌─────────────────────────────────────────────────────────────────┐
│  NORMAL MODE                                                     │
│  Camera RTSP → FFmpeg → YouTube (viewers watch live feed)       │
│                                                                  │
│  ↓ RTSP health check fails (every 3 seconds)                    │
│                                                                  │
│  FALLBACK MODE (instant switch!)                                │
│  "We'll Be Right Back" + Overlays → FFmpeg → YouTube            │
│  (YouTube stream stays ALIVE - viewers never bounce!)           │
│                                                                  │
│  ↓ RTSP health check succeeds                                   │
│                                                                  │
│  NORMAL MODE (seamless switch back)                             │
│  Camera RTSP → FFmpeg → YouTube                                 │
└─────────────────────────────────────────────────────────────────┘
```

### Key Features

| Feature | Description |
|:--------|:------------|
| **Unified Overlays** | BRB screen shows Weather, Ads, and Time overlays — looks like your live stream |
| **Instant Recovery** | Switches back within 3 seconds of camera coming online |
| **Zombie Detection** | Detects frozen streams even if FFmpeg process is alive |
| **3-Retry Startup** | Won't immediately fall back if camera is slow to boot |

### Configuration

| Variable | Default | Description |
|:---------|:--------|:------------|
| `FALLBACK_ENABLED` | `true` | Enable automatic fallback screen |

### What You'll See in Logs

```
# When camera goes down:
[Fallback] RTSP Ping Failed - Killing PID 1234...
[Fallback] Starting 'We'll Be Right Back' stream (With Overlays)...

# When camera recovers:
[Fallback] RTSP Recovered! Killing BRB Stream (PID 5678) to switch...
FFmpeg started (PID: 9012)

# Zombie detection:
[ERROR] FFmpeg FROZEN (Size static at 12345 for 12s). Killing...
```

---

## Self-Healing Watchdog

The watchdog monitors your stream and automatically recovers from failures.

### How It Works

1. **Gives every encoder start a grace period** (`WATCHDOG_STARTUP_DELAY`, 180 s) — boot, a
   Start from the WebUI, a supervisor respawn. YouTube needs minutes to create and auto-start a
   broadcast; nothing is judged before then.
2. **Asks YouTube** (directly, through the Data API, when the credentials are set; otherwise via
   your `youtube_status.php`) whether a broadcast is live **and whether the ingest is receiving
   data** (`liveStreams.status.healthStatus`: good / ok / bad / noData).
3. **Waits for the offline verdict to persist** (`WATCHDOG_OFFLINE_GRACE`, 120 s past the grace).
4. **Decides what kind of failure it is:**
   - YouTube **is receiving** the stream and has an **upcoming broadcast bound to it** that it does
     not start ("Preparing stream" in Studio) → the watchdog **presses Go Live through the API**
     (`liveBroadcasts.transition`), via the monitor/testing stage when the broadcast has one.
   - YouTube **is receiving** the stream but no broadcast exists → the encoder reconnected before
     YouTube saw the stream end, so auto-start never fired. The watchdog does a **cold restart**:
     stop, wait until YouTube reports the stream inactive (up to `WATCHDOG_COLD_RESTART_MAX_GAP`),
     wait `WATCHDOG_COLD_RESTART_MARGIN` more, start. If that does not bring a broadcast up it
     **stands by** and says so (dashboard, timeline, Discord): check that the stream key has a
     broadcast with **auto-start** enabled in YouTube Studio, or press **Go Live** there. Another
     cold restart is tried every `WATCHDOG_COLD_RESTART_INTERVAL` while the condition lasts.
   - YouTube reports **no data** (or health is unknown) → a real publishing failure, recover.
   - `WATCHDOG_MAX_RECOVERIES` recoveries in a row did not help and the encoder is healthy
     (running, frames advancing) → stand by rather than keep disconnecting viewers. The standby
     lifts as soon as the stream goes live, the encoder itself stalls, or you press Stop/Start.
5. **Checks** RTSP source health before attempting restart (prevents loops when camera is down)
6. **Stops** FFmpeg gracefully (SIGINT → SIGTERM → SIGKILL)
7. **Waits** with exponential backoff (10s → 20s → 40s... up to 15 min) — **Stop** in the WebUI
   ends the wait immediately, and Start/Try again now cancels it
8. **Restarts** via the existing start.sh loop
9. **Verifies** for up to `WATCHDOG_VERIFICATION_TIMEOUT` (300 s) that the stream is stable
10. **Sets** broadcast to PUBLIC (if YouTube API configured)
11. **Notifies** via Discord (if configured)

### Quick Setup

With the YouTube API credentials (recommended — this is also what enables the ingest-health
verdict and the dashboard's YouTube panel):

```yaml
environment:
  - WATCHDOG_ENABLED=true
  - YOUTUBE_CLIENT_ID=...
  # + secrets youtube_client_secret, youtube_refresh_token
  - WATCHDOG_RTSP_CHECK=true
```

Without them, deploy the included `youtube_status.php` to your web server and point the watchdog
at it. It should return:
```json
{"status": "live", "viewers": 123}
// or
{"status": "offline"}
```
```yaml
environment:
  - WATCHDOG_ENABLED=true
  - WATCHDOG_STATUS_URL=https://yourdomain.com/youtube_status.php
```
The PHP endpoint only knows whether a broadcast is active, so the "receiving but not live"
standby is not available that way — the `WATCHDOG_MAX_RECOVERIES` cap still is.

### Watchdog vs Fallback Mode

These two features work together but serve different purposes:

| Feature | Purpose | Trigger |
|:--------|:--------|:--------|
| **Fallback Mode** | Keep YouTube alive during camera outages | RTSP port unreachable |
| **Watchdog** | Recover from YouTube-side failures | YouTube API reports "offline" |

The watchdog recognizes when Fallback Mode is active and won't try to restart during a camera outage.

---

## Discord Notifications

Get instant alerts for:
- 🔴 Stream went offline
- 🟢 Stream recovered
- 🟠 RTSP source unreachable
- 🔴 YouTube API errors

### Setup

1. Create a Discord webhook in your server settings
2. Add your User ID for @mentions (optional)

```yaml
environment:
  - DISCORD_USER_ID=123456789012345678
```

The webhook URL itself is the secret `discord_webhook_url` (WebUI → Settings → Keys & passwords).

---

## YouTube API Setup Guide

The YouTube API enables automatic stream visibility restoration after recovery.

> A longer, step-by-step version in plain language, including what the API unlocks and the
> "sign-in stops working after 7 days" trap, is in the [Keys guide](keys.md#youtube-sign-in-youtube-data-api).

### Step 1: Create OAuth Credentials

1. Go to [Google Cloud Console](https://console.cloud.google.com/)
2. Create a new project or select existing
3. Enable **YouTube Data API v3**
4. Go to **Credentials** → **Create Credentials** → **OAuth 2.0 Client ID**
5. Choose **Web application**
6. Add `https://developers.google.com/oauthplayground` to redirect URIs
7. Save your **Client ID** and **Client Secret**

### Step 2: Get Refresh Token

1. Go to [OAuth 2.0 Playground](https://developers.google.com/oauthplayground)
2. Click gear icon → Enable "Use your own OAuth credentials"
3. Enter your Client ID and Secret
4. In Step 1, manually type: `https://www.googleapis.com/auth/youtube`
5. Authorize and get your **Refresh Token**

### Step 3: Configure VantageCam

```yaml
environment:
  - YOUTUBE_CLIENT_ID=xxxxx.apps.googleusercontent.com
```

The client secret and refresh token are secrets (`youtube_client_secret`,
`youtube_refresh_token`): enter them in **Settings → Keys & passwords**, then restart the container.

### Step 4: Deploy Status Endpoint

Upload `youtube_status.php` to your web server and create a config file:

```php
// /etc/vantagecam/youtube_config.php
define('YOUTUBE_CLIENT_ID', 'your_client_id');
define('YOUTUBE_CLIENT_SECRET', 'your_client_secret');
define('YOUTUBE_REFRESH_TOKEN', 'your_refresh_token');
```

---

## Home Assistant

### Connect

1. In Home Assistant: your profile → **Security** → **Long-lived access tokens** → create one.
2. On the container:
   ```yaml
   - HA_URL=http://homeassistant.local:8123
   ```
   and the token as the secret `ha_token` (WebUI → Settings → Keys & passwords).
3. Restart. **Admin WebUI → Home Assistant** shows the link (websocket or REST), HA's version, and
   how many entities it cached. **Test connection** checks the token.

### Presence rules

Each rule has a condition and an action.

| Part | Options |
|:-----|:--------|
| **When** | any of / all of / none of the selected people is home — or ignore people entirely |
| **And only if** | an HA entity is `on` (input_boolean, binary_sensor, calendar, schedule, switch) — optional |
| **Between** | a start and end date, optionally repeating every year — optional |
| **Then show** | Camera, or any scene |
| **And set audio** | leave as is / muted / camera audio / music — optional, restarts the encoder |

Rules are checked top to bottom and the first true one wins. Rules hold while true and revert
when false; a manual take while a rule is engaged stands it down until the condition next changes.
Off by default — the master toggle enables them.

### Events into Home Assistant

Every timeline entry fires as `vantagecam_<type>` and as `vantagecam_event`, with
`data.type`, `data.level`, `data.message`, `data.ts`. Types: `camera_down`, `camera_up`,
`encoder_start`, `encoder_fail`, `fallback_enter`, `fallback_exit`, `operator_stop`,
`operator_start`, `program`, `audio`, `visibility`, `schedule`, `presence`, `sponsor`, `boot`.

```yaml
automation:
  - alias: "VantageCam camera down"
    trigger:
      - platform: event
        event_type: vantagecam_camera_down
    action:
      - service: notify.mobile_app_your_phone
        data:
          title: "VantageCam"
          message: "{{ trigger.event.data.message }}"
```

### Health sensors (MQTT)

With the MQTT bridge configured, discovery adds four binary sensors — **Camera reachable**,
**Encoder running**, **Broadcasting**, **Technical difficulties card** — and a **Timeline** event
entity carrying the same events as above, for setups that prefer entities to event triggers.

### MQTT switch and scene selector

Set `MQTT_HOST` and the container publishes Home Assistant autodiscovery. A device appears
by itself with an **Away** switch, a **Scene** selector and an **On Air** sensor — no YAML.

```yaml
- MQTT_HOST=192.168.1.10
- MQTT_USER=vantagecam
# password: secret mqtt_pass (WebUI → Settings → Keys & passwords)
```

It works with any broker, not just Home Assistant:

| Topic | Direction | Payload |
|:------|:----------|:--------|
| `vantagecam/program/set` | in | `live`, `away`, `toggle`, `on`, `off`, or a scene id |
| `vantagecam/scene/set` | in | a scene's display name, or its id |
| `vantagecam/program/state` | out (retained) | `live` or the scene id on air |
| `vantagecam/scene/state` | out (retained) | `Camera` or the scene name |
| `vantagecam/availability` | out (retained) | `online` / `offline` (last will) |

State is published whichever way it changed, so a take in the WebUI updates Home Assistant
within a second and vice versa. Unknown payloads are logged and ignored — a bad automation
cannot take the stream down.

---

## Alert System

VantageCam supports government weather alerts from:
- **Environment Canada** (CAP alerts)
- **US National Weather Service** (via Open-Meteo)

### Alert Priority

| Priority | Examples | Display |
|:---------|:---------|:--------|
| 🔴 Extreme | Tornado, Severe Thunderstorm, Hurricane, Blizzard, Extreme Cold, Heat Warnings | Flashing red banner |
| 🟠 Severe | Winter Storm / Snow Squall / Flash Flood Watches, unrecognized Warnings | Solid orange banner |
| 🟡 Moderate | Advisories, other Watches | Yellow banner |
| ⚪ Minor | Statements (compact), Ended notices | Gray banner |

Environment Canada alerts carry an official colour level, which takes priority over
the keyword classification above. Near the CA/US border, set `ALERT_COUNTRY=CA` or
`US` to pin the alert source.

### Compact Statements

Long-duration events (Heat Waves, Air Quality Statements) display in a compact format to save screen space.

---

## Sponsor Management

### Folder Structure

```
/config/ads/
├── topleft/
│   ├── DAY/      # sunrise → sunset (or DAY_START_HOUR → DAY_END_HOUR)
│   └── NIGHT/    # sunset → sunrise
└── topright/
    ├── DAY/
    └── NIGHT/
```

Which folder is airing is decided by `DAY_NIGHT_MODE` — solar times by default, the fixed
clock schedule if you set `clock`. **Admin WebUI → Schedule & Airtime** shows the current
answer and today's sunrise/sunset.

### Supported Formats
- PNG (recommended - supports transparency)
- JPEG
- WebP

### Behavior

| Position | Rotation | Notes |
|:---------|:---------|:------|
| Top-Left | Every 30s (configurable) | Always visible |
| Top-Right | Show 20s, hide 5 min | Periodic display |

> With `DAY_NIGHT_MODE=sun` the DAY/NIGHT folders switch at real sunrise/sunset for your
> coordinates instead of the fixed `DAY_START_HOUR`/`DAY_END_HOUR` clock.

### Scheduling & Reporting

**Admin WebUI → Sponsors** manages the campaign side without touching the filesystem:

- **Enable / disable** a logo without deleting it
- **Run dates** — `start` and `end` (`YYYY-MM-DD`, either may be blank for open-ended).
  A logo outside its window is skipped when the rotation playlist is built.
- **Note** — free text, e.g. the invoice number or contact
- **Impressions & airtime** — counted as the logo is actually displayed, all-time and over
  a rolling window (default 30 days)
- **CSV export** — `Download report` in the UI, or
  `curl -u admin:pass http://host:9999/api/sponsors/report.csv?days=30 -o report.csv`

Schedules live in `/config/ads/sponsors.json` and stats in `/config/ads/sponsor_stats.json`;
both are updated under a file lock, so the two overlay slots can't clobber each other.

---

## Advanced Configuration

Every variable the container reads is listed below, with the default that is actually
compiled in. Anything not listed here is internal and not configurable.

### Required

| Variable | Default | Description |
|:---------|:--------|:------------|
| `RTSP_SOURCE` | - | Camera RTSP URL. **With credentials it is a secret** (`rtsp_source`, see [Secrets](#secrets)); a URL without credentials may stay here. |
| `ADMIN_USER` | `cam_admin` | Username for the Admin WebUI and the RTSP output |
| `ADMIN_PASS` | - | **Secret** `admin_pass`. **The WebUI refuses every request while it is unset or a shipped default** (`your_secure_password`, `change_me_please`). |
| `DISABLE_LOGIN` | `false` | `true` turns the WebUI login off completely. Only for a WebUI that a reverse proxy already protects with its own login — anyone who reaches port 9999 then controls the stream. |
| `YOUTUBE_KEY` | - | **Secret** `youtube_key`. Without it the container still runs (preview, overlays, weather) but publishes nothing. Adding the first key needs a container restart. |
| `KEYFRAME_SECONDS` | `2` | Keyframe interval in seconds, enforced by time regardless of camera frame rate (YouTube recommends 2, max 4). `0` disables and leaves only `-g 60`. |
| `RECONNECT_SETTLE_SECONDS` | `3` | Pause between one encoder ending and the next publishing with the same key, so the ingest can drop the old session first. |

### User Permissions

| Variable | Default | Description |
|:---------|:--------|:------------|
| `PUID` | `0` (root) | User ID for file ownership |
| `PGID` | `0` (root) | Group ID for file ownership |

> **Unraid Users:** Set `PUID=99` and `PGID=100` to match the "nobody:users" standard.

### Video Output

| Variable | Default | Description |
|:---------|:--------|:------------|
| `HARDWARE_ACCEL` | `true` | Use VAAPI encoding (falls back to software automatically if VAAPI fails) |
| `VAAPI_DEVICE` | `/dev/dri/renderD128` | GPU device |
| `HW_DECODE` | `auto` | Decode and scale the camera on the GPU as well (VAAPI), not only encode. `auto` probes the camera at startup and falls back to CPU decode if the GPU can't decode it; `false` always decodes on the CPU |
| `GPU_OVERLAYS` | `auto` | Blend the overlays on the GPU too (`overlay_vaapi`), so frames never leave the GPU between decode and encode. `auto` probes the full pipeline at startup and falls back to CPU blending if the GPU can't do it; `false` always blends on the CPU |
| *(automatic)* | | **GPU decoder guard.** After a GPU hang the driver can leave FFmpeg running with a decoder that fails on every picture: the stream stays live but the picture is broken, and the log fills with `hardware accelerator failed to decode picture`. This is detected within about 10 seconds. The "We'll Be Right Back" screen goes on air (when `FALLBACK_ENABLED=true`) while the GPU pipeline is tested, then the camera returns: on the GPU if the test passed, otherwise decoded on the CPU for 30 minutes before the GPU is tried again. A second fault within 15 minutes also goes to CPU decode. Each switch is a new encoder connecting to YouTube, so there is a few seconds without video at each one; the broadcast stays live. Look for `[GPU] Hardware decoder stopped working` in the log and the event timeline. The repeated error lines are hidden from the log after the first few |
| `YOUTUBE_QUALITY` | `22` | QVBR quality target for the VAAPI YouTube encode (lower = sharper, more bits), capped at `YOUTUBE_BITRATE`. If the driver has no QVBR, VBR at ~83% of `YOUTUBE_BITRATE` is used |
| `SOFTWARE_PRESET` | `faster` | x264 preset — only used when `HARDWARE_ACCEL=false` |
| `SOFTWARE_CRF` | `23` | x264 quality, lower is better — only used when `HARDWARE_ACCEL=false` |
| `SCALING_MODE` | `fill` | `fill` zooms/crops to 16:9, `fit` letterboxes |
| `VIDEO_BITRATE` | `14M` | Internal pipeline bitrate |
| `VIDEO_FPS` | `30` | Framerate |
| `ENABLE_LOCAL_STREAM` | `false` | Publish a local RTSP copy on 8554 via MediaMTX. Leave `false` for direct-to-YouTube (saves CPU/RAM). |

### YouTube

| Variable | Default | Description |
|:---------|:--------|:------------|
| `YOUTUBE_URL` | `rtmp://a.rtmp.youtube.com/live2` | RTMP ingest |
| `YOUTUBE_KEY` | - | Stream key |
| `YOUTUBE_WIDTH` | `2560` | Output width |
| `YOUTUBE_HEIGHT` | `1440` | Output height |
| `YOUTUBE_BITRATE` | `4500k` | Upload bitrate |

### Admin WebUI & Preview

| Variable | Default | Description |
|:---------|:--------|:------------|
| `ADMIN_WEBUI_ENABLED` | `true` | Enable the dashboard |
| `ADMIN_PORT` | `9999` | Port the dashboard listens on |
| `ADMIN_BIND` | `0.0.0.0` | Bind address. Set `127.0.0.1` to expose it only through a reverse proxy on the same host. |
| `PREVIEW_FPS` | `5` | Preview frame rate (1–15) |
| `PREVIEW_WIDTH` | `960` | Preview width in pixels |
| `PREVIEW_QUALITY` | `6` | MJPEG quality (2 best – 31 worst) |
| `PREVIEW_IDLE_TIMEOUT` | `120` | Seconds without viewers before the preview auto-stops |
| `PREVIEW_LOW_CPU` | `false` | Decode keyframes only (~1 fps, big CPU saving on 4K cameras) |

### Fallback Mode

| Variable | Default | Description |
|:---------|:--------|:------------|
| `FALLBACK_ENABLED` | `true` | Show the "We'll Be Right Back" screen when the camera is unreachable |

### Self-Healing Watchdog

The watchdog only starts when `WATCHDOG_ENABLED=true` **and** `YOUTUBE_KEY` is set — with
no key there is no broadcast to watch.

| Variable | Default | Description |
|:---------|:--------|:------------|
| `WATCHDOG_ENABLED` | `false` | Enable watchdog |
| `WATCHDOG_STATUS_URL` | - | Fallback status endpoint URL, used only when the YouTube API credentials are not set (see [YouTube API Setup](#youtube-api-setup-guide)) |
| `WATCHDOG_STARTUP_DELAY` | `180` | Grace given to **every** encoder start before "offline" counts (seconds) |
| `WATCHDOG_OFFLINE_GRACE` | `120` | How long the stream must stay offline (past the grace) before a recovery starts |
| `WATCHDOG_MAX_RECOVERIES` | `3` | Futile recoveries in a row after which a locally healthy encoder is left alone |
| `WATCHDOG_COLD_RESTART_MAX_GAP` | `180` | Cold restart: longest wait for YouTube to report the stream inactive before relaunching anyway |
| `WATCHDOG_COLD_RESTART_MARGIN` | `45` | Cold restart: extra seconds after YouTube reports inactive, before relaunching |
| `WATCHDOG_GO_LIVE` | `true` | Press Go Live through the API when a bound broadcast is ready and receiving but not started |
| `WATCHDOG_GO_LIVE_ATTEMPTS` | `2` | Go Live attempts per episode before falling back to a cold restart |
| `WATCHDOG_GO_LIVE_READY_SECONDS` | `60` | How long YouTube may park a bound broadcast at "ready" ("Preparing stream") before Go Live is pressed, grace periods notwithstanding |
| `WATCHDOG_REBIND` | `true` | Bind our stream to the channel's upcoming broadcast when it sits on another stream key |
| `WATCHDOG_CREATE_BROADCAST` | `true` | Create a broadcast through the API when YouTube is receiving us, a cold restart failed and no broadcast exists |
| `YOUTUBE_BROADCAST_TITLE` | - | Title for broadcasts VantageCam creates (default: copied from the channel's last broadcast) |
| `YOUTUBE_BROADCAST_DESCRIPTION` | - | Description for broadcasts VantageCam creates (default: copied from the last broadcast) |
| `WATCHDOG_COLD_RESTART_MAX_MARGIN` | `300` | Cap for the doubling post-inactive wait across cold restarts in one episode |
| `WATCHDOG_COLD_RESTART_INTERVAL` | `600` | How often a cold restart is retried while YouTube receives the stream but nothing is live |
| `WATCHDOG_CHECK_INTERVAL` | `30` | Check interval (seconds) |
| `WATCHDOG_INITIAL_DELAY` | `10` | Initial backoff delay, doubling each failure |
| `WATCHDOG_MAX_DELAY` | `900` | Backoff ceiling (15 min) |
| `WATCHDOG_STABILITY_THRESHOLD` | `30` | Stable seconds required to reset the backoff |
| `WATCHDOG_VERIFICATION_TIMEOUT` | `300` | Time to wait for YouTube to report "live" after a restart |
| `WATCHDOG_RTSP_CHECK` | `true` | Verify the camera is reachable before restarting |
| `WATCHDOG_VERBOSE` | `true` | Detailed logging |
| `YOUTUBE_POLL_SECONDS` | `45` | How often the dashboard and watchdog poll YouTube (one shared cache; 3 quota units per poll) |
| `YOUTUBE_POLL_HEALTHY_SECONDS` | `120` | The same poll while the broadcast is live and YouTube reports a good ingest (saves about half the daily quota) |

### Discord Notifications

| Variable | Default | Description |
|:---------|:--------|:------------|
| `DISCORD_WEBHOOK_URL` | - | **Secret** `discord_webhook_url` ([Secrets](#secrets)). Webhook URL |
| `DISCORD_USER_ID` | - | Your user ID for @mentions |

### YouTube API

Needed for the watchdog's auto-PUBLIC recovery, the dashboard's visibility switch, the
viewer count, and automatic visibility during outages.

| Variable | Default | Description |
|:---------|:--------|:------------|
| `YOUTUBE_CLIENT_ID` | - | OAuth Client ID |
| `YOUTUBE_CLIENT_SECRET` | - | **Secret** `youtube_client_secret` ([Secrets](#secrets)). OAuth Client Secret |
| `YOUTUBE_REFRESH_TOKEN` | - | **Secret** `youtube_refresh_token` ([Secrets](#secrets)). OAuth Refresh Token |

### Weather & Alerts

| Variable | Default | Description |
|:---------|:--------|:------------|
| `WEATHER_ENABLED` | `true` | Render the weather/alert overlay at all |
| `WEATHER_LAT` | `40.7128` | Latitude — also used for sunrise/sunset when `DAY_NIGHT_MODE=sun` |
| `WEATHER_LON` | `-74.0060` | Longitude |
| `WEATHER_LOCATION` | `My City` | Display name on the overlay |
| `WEATHER_TIMEZONE` | `America/Toronto` | Timezone (also sets the container's `TZ`) |
| `CAMERA_HEADING` | `E` (90°) | Direction the camera faces — compass point or degrees |
| `ALERTS_UPDATE_INTERVAL` | `900` | Update interval (seconds) |
| `ALERT_COUNTRY` | auto | Force alert source: `CA` (Environment Canada) or `US` (NWS). Recommended near the border. |
| `FLASH_ON_DURATION` | `0.7` | Seconds an extreme-alert overlay stays lit while flashing |
| `FLASH_OFF_DURATION` | `0.3` | Seconds it stays dark |
| `WEATHER_DEBUG` | `false` | Verbose weather logging |

### Sponsor Overlays

| Variable | Default | Description |
|:---------|:--------|:------------|
| `SCALE_TL` | `500` | Top-left max width (px) |
| `SCALE_TR` | `400` | Top-right max width (px) |
| `OVERLAYAD_ROTATE_TIMER` | `30` | Top-left rotation (seconds) |
| `TR_SHOW_SECONDS` | `20` | Top-right visible time |
| `TR_HIDE_SECONDS` | `300` | Top-right hidden time |
| `DAY_START_HOUR` | `6` | Day mode start — only used when `DAY_NIGHT_MODE=clock` |
| `DAY_END_HOUR` | `20` | Night mode start — only used when `DAY_NIGHT_MODE=clock` |

*Overlay positions and sizes are set in **Admin WebUI → Overlay Layout**, not by variables;
`SCALE_TL`/`SCALE_TR` are the fallback sizes used until you save a layout.*

### Day / Night Switching

| Variable | Default | Description |
|:---------|:--------|:------------|
| `DAY_NIGHT_MODE` | `sun` | `sun` follows real sunrise/sunset for `WEATHER_LAT`/`WEATHER_LON`; `clock` uses the fixed `DAY_START_HOUR`/`DAY_END_HOUR` |
| `SUN_OFFSET_MINUTES` | `0` | Positive switches that many minutes after sunrise and before sunset (a tighter day); negative widens it |

*Falls back to the clock schedule automatically whenever the solar lookup fails, so a
network outage can never leave the overlays in the wrong mode.*

### Simulcast

| Variable | Default | Description |
|:---------|:--------|:------------|
| `SIMULCAST_URLS` | - | **Secret** `simulcast_urls`: comma-separated extra `rtmp://` / `rtmps://` destinations, each a **complete** URL including its own key |

```
rtmp://live-api-s.facebook.com:80/rtmp/FB-KEY,rtmp://ingest.twitch.tv/app/TW-KEY
```

*Every leg (YouTube included) carries `onfail=ignore` — a destination that refuses the
connection is dropped and the rest keep publishing. Each destination goes through the
local RTMP relay, so its key never appears in a process listing or a log.*

### Automatic Visibility

Requires the YouTube API credentials above.

| Variable | Default | Description |
|:---------|:--------|:------------|
| `AUTO_VISIBILITY_ENABLED` | `false` | Hide the broadcast while the BRB screen is up |
| `OUTAGE_VISIBILITY` | `unlisted` | Visibility applied during an outage |
| `HEALTHY_VISIBILITY` | `public` | Fallback restore target if the pre-outage value can't be read |
| `OUTAGE_GRACE_SECONDS` | `120` | How long the outage must persist before hiding |
| `RECOVERY_GRACE_SECONDS` | `120` | How long health must hold before restoring |

### Audio API

| Variable | Default | Description |
|:---------|:--------|:------------|
| `AUDIO_API_KEY` | - | **Secret** `audio_api_key` ([Secrets](#secrets)). Require `X-API-Key` on the audio endpoints (port 9998). Unset means no auth — keep the port on your LAN. |

### Home Assistant connector

Entirely optional — with `HA_URL` or `HA_TOKEN` unset the connector never starts.

| Variable | Default | Description |
|:---------|:--------|:------------|
| `HA_URL` | - | Home Assistant base URL, e.g. `http://homeassistant.local:8123` |
| `HA_TOKEN` | - | **Secret** `ha_token` ([Secrets](#secrets)). A long-lived access token from your HA profile |
| `HA_VERIFY_TLS` | `true` | Set `false` for a self-signed HTTPS certificate |
| `HA_EVENTS` | `true` | Fire timeline entries into HA's event bus |
| `HA_EVENT_PREFIX` | `vantagecam` | Event type prefix (`<prefix>_camera_down`, …) |
| `HA_DOMAINS` | `person,device_tracker,zone,input_boolean,binary_sensor,calendar,schedule,switch,input_select` | Entity domains cached for rules; everything else in HA is ignored |

### MQTT / Home Assistant

Entirely optional — with `MQTT_HOST` unset the bridge never starts.

| Variable | Default | Description |
|:---------|:--------|:------------|
| `MQTT_HOST` | - | Broker address. Setting this enables the bridge. |
| `MQTT_PORT` | `1883` | Broker port |
| `MQTT_USER` | - | Broker username (leave unset for anonymous brokers) |
| `MQTT_PASS` | - | **Secret** `mqtt_pass` ([Secrets](#secrets)). Broker password |
| `MQTT_TLS` | `false` | Connect with TLS |
| `MQTT_PREFIX` | `vantagecam` | Topic prefix — change it if you run more than one camera |
| `MQTT_DISCOVERY` | `true` | Publish Home Assistant autodiscovery |
| `MQTT_DISCOVERY_PREFIX` | `homeassistant` | Home Assistant's discovery prefix |
| `MQTT_DEVICE_NAME` | `<WEATHER_LOCATION> Live` | Device name shown in Home Assistant |

*Run two cameras against one broker by giving each its own `MQTT_PREFIX`.*

---

## Audio Control API

Control stream audio via HTTP:

| Action | Command |
|:-------|:--------|
| Status | `curl -H "X-API-Key: KEY" http://IP:9998/audio/status` |
| Unmute | `curl -X POST -H "X-API-Key: KEY" http://IP:9998/audio/unmute` |
| Mute | `curl -X POST -H "X-API-Key: KEY" http://IP:9998/audio/mute` |
| Music | `curl -X POST -H "X-API-Key: KEY" http://IP:9998/audio/music` |
| Toggle | `curl -X POST -H "X-API-Key: KEY" http://IP:9998/audio/toggle` |
| Health | `curl http://IP:9998/health` |

### Audio Modes

| Mode | Description |
|:-----|:------------|
| `muted` | Silent audio (default) |
| `unmuted` | Camera's original audio |
| `music` | Stream MP3 playlist from `/config/music/` |

### Music Streaming Setup

1. Create the music folder: `/config/music/`
2. Add MP3 files to the folder
3. Enable music mode via API: `POST /audio/music`

The playlist plays all MP3 files in alphabetical order, then loops back to the beginning. Switching to music mode while no MP3 files exist will fall back to muted.

> Set `AUDIO_API_KEY` to require authentication. Health endpoint always works without auth.

---

## Stream Won't Start?

FFmpeg collapses every publishing failure into `I/O error`, so start by identifying **which layer**
is broken. Open **Admin WebUI → System → Troubleshooting → Test the connection**, or from a shell:

```bash
docker exec vantagecam python3 /ingest_probe.py --text "$YOUTUBE_URL"
```

| Probe result | Meaning | Fix |
|:-------------|:--------|:----|
| **DNS FAILED** | The container can't resolve the ingest host | Fix the container's DNS |
| **TCP FAILED** | The port is blocked before TLS is attempted | A firewall/ISP is blocking outbound `rtmps` 443 or `rtmp` 1935. Try the other ingest. |
| **TLS FAILED** (works without verification) | Stale/missing CA trust store | Refresh `ca-certificates` in the image |
| **TLS FAILED** (fails either way) | Something is terminating TLS on that port (deep packet inspection / transparent proxy) | Switch to `YOUTUBE_URL=rtmp://a.rtmp.youtube.com/live2` |
| **All ok**, stream still won't start | The network path is fine, so the ingest is rejecting the *session* | Reset the key in YouTube Studio; make sure only one encoder is running |
| **Stream key format** flagged | An invisible character (usually a `\r` from editing a template) is in `YOUTUBE_KEY` | Re-paste the key with no trailing space or newline |

### Why the FFmpeg error alone can't tell you

With `rtmps://`, FFmpeg tunnels the **entire** RTMP session — handshake, connect,
and publish (which is where the stream key is sent) — through one `tls://` context.
Every read or write in that session reports failure through the same TLS error path,
so a message like:

```
[tls @ ...] IO error: End of file
Error opening output files: I/O error
```

means only *"the ingest closed the connection at some point"*. It does **not** tell you
whether that happened during the TLS handshake (network interception) or after your key
was sent (key rejected). Do not conclude "it's not the key" from this message.

To actually localise it, publish a synthetic test with verbose logging and no camera,
overlays or competing publisher:

```bash
docker stop vantagecam
docker run --rm --entrypoint ffmpeg ghcr.io/mcgeaverbeaver/vantagecamlive:latest \
  -hide_banner -loglevel verbose -re \
  -f lavfi -i testsrc2=s=1280x720:r=30 -f lavfi -i anullsrc=cl=stereo:r=44100 \
  -c:v libx264 -preset veryfast -b:v 2500k -g 60 -c:a aac -b:a 128k -t 30 \
  -f flv "$YOUTUBE_URL/YOUR_KEY"
```

| What you see | Meaning |
|:-------------|:--------|
| It streams, and YouTube Studio shows a preview | Key and ingest are both fine — the container's retry loop was the problem |
| RTMP lines (`Handshaking...`, `Server version`) **before** the EOF | TLS came up; YouTube rejected the **session** → reset the stream key |
| EOF with **no** RTMP lines at all | The TLS transport is being cut → network interception; try `rtmp://` on 1935 |

Stopping the container first is essential — a second publisher on the same key produces
the middle result and will mislead you.

> ⚠️ **Only one encoder may use a stream key at a time.** If an older container is still running
> (or several restarts overlapped), YouTube rejects the newcomer. Confirm with
> `docker ps | grep vantagecam` before hunting further.

---

## Troubleshooting

### File Permissions (Unraid)

**Files owned by root instead of nobody:users**
- Set `PUID=99` and `PGID=100` in your container config
- Run once to fix existing files: `chown -R nobody:users /mnt/user/appdata/vantagecam`

### Fallback Mode Issues

**Stream goes to BRB immediately on boot**
- This can happen if your camera takes a long time to initialize
- The 3-retry mechanism should handle this, but check camera responsiveness

**"Ping Failed" loop during camera reboot**
- The BRB stream is stopped as soon as the camera answers again; if the loop continues, check the camera's network connection

**BRB screen doesn't show overlays**
- Verify overlay files exist in `/config/`
- Check logs for overlay loading errors

### Watchdog Issues

**"YouTube API credentials not configured"**
- This is informational, not an error. Auto-PUBLIC is optional.

**Watchdog not starting**
- Verify `WATCHDOG_ENABLED=true`
- Verify `YOUTUBE_KEY` is set
- Check `WATCHDOG_STATUS_URL` is accessible

**RTSP source shows unreachable**
- Verify camera is powered on and network-accessible
- Check RTSP URL format: `rtsp://user:pass@ip:port/path`

### YouTube API Issues

**`redirect_uri_mismatch`**
- Add `https://developers.google.com/oauthplayground` to OAuth credentials redirect URIs

**`invalid_scope`**
- Don't use dropdown in OAuth Playground
- Manually type: `https://www.googleapis.com/auth/youtube`

**`insufficient authentication scopes`**
- Regenerate refresh token with correct scope

**Token expires after 7 days**
- Publish your app in OAuth consent screen, OR
- Regenerate token weekly

### Stream Issues

**"Could not find ref with POC" errors**
- Rare, because the camera is read over TCP with buffering
- If persistent, check network stability between camera and server

**"RTP: bad cseq" errors**
- Should not happen with TCP transport and buffering
- If still occurring, increase `buffer_size` in start.sh

**"deprecated pixel format" warnings**
- Harmless FFmpeg warning, ignore

**FFmpeg FROZEN detected**
- Zombie Killer detected a stalled stream and is recovering
- Check camera connection stability

**Container shows "unhealthy"**
- Check if Audio API is responding: `curl http://IP:9998/health`
- Check FFmpeg is running: `docker exec vantagecam ps aux | grep ffmpeg`

---

## Building the Image

Images are built and published by the GitHub Actions workflow on every push to `main` and on
`vX.Y.Z` tags (docs-only pushes are skipped; it can also be run by hand). A newer push to
`main` cancels a build still running for an older commit, and only the newest commit moves
`latest`; version tag builds always run to the end (see [CONTRIBUTING.md](../CONTRIBUTING.md)).
`build.sh` on a self-hosted build box does exactly the same job without Actions:

| Builds | Tags | When |
|:-------|:-----|:-----|
| linux/amd64 with the Intel VAAPI drivers | `<sha>`, `latest`, `X.Y.Z` + `X.Y` | `latest` only from `main`; semver only when HEAD carries a `vX.Y.Z` git tag (or `--tag`) |
| linux/arm64 without Intel | `<sha>-arm64`, `latest-arm64` | from `main` or a version tag, `latest-arm64` only from `main` (`--arm64` forces it, `--amd64-only` skips it) |

It also syntax-checks `start.sh` and every Python module first, refuses to publish from a tree
with uncommitted changes, and keeps the build cache in the registry (`:buildcache-amd64` /
`:buildcache-arm64`) in place of the Actions cache.

**One-time setup on the build box** (Ubuntu):

```bash
sudo apt install -y git docker.io docker-buildx
sudo usermod -aG docker "$USER" && newgrp docker

# GitHub CLI - one browser login covers git (clone/pull) AND the image push
sudo apt install -y gh || sudo snap install gh
gh auth login -h github.com -p https -w -s write:packages     # pick "Login with a web browser", say Yes to git credentials
printf 'protocol=https\nhost=github.com\n' | git credential reject   # forget any old token git had stored

git clone https://github.com/McGeaverBeaver/VantageCamLive.git /mnt/ssdbuilds/vantagecam
ln -s /mnt/ssdbuilds/vantagecam ~/vantagecam
```

`build.sh` takes the registry token from `gh auth token`, so there is nothing else to configure.
(Without `gh`, set `GHCR_USER`/`GHCR_TOKEN` in `~/.config/vantagecam/build.env` instead, or
`docker login ghcr.io` by hand. `--no-push` needs no login at all.)

**Each release:**

```bash
cd ~/vantagecam && ./build.sh --pull --amd64-only  # pull main, build, push :latest + :<sha>
./build.sh --pull                                      # the same plus the (slow, emulated) arm64 image
./build.sh --pull --tag vX.Y.Z                         # also publish X.Y.Z and X.Y (HEAD must be tagged/clean)
./build.sh --no-push                                   # local test build only, loaded into docker
./build.sh --help                                      # every option
```

Then on the streaming host: `docker compose pull && docker compose up -d`.
