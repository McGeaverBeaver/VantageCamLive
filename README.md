# VantageCam Live

[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Docker Build](https://github.com/McGeaverBeaver/VantageCamLive/actions/workflows/docker-build.yml/badge.svg)](https://github.com/McGeaverBeaver/VantageCamLive/actions/workflows/docker-build.yml)

**Turn an ordinary security camera into a 24/7 YouTube live stream that looks after itself.**

VantageCam Live takes the picture from a network camera (RTSP), adds live weather,
government weather warnings and sponsor logos, and sends it to YouTube around the clock.
When the camera or the connection has a problem, it keeps the broadcast alive and puts
things right by itself. Everything is run from an admin page that works on a phone.

A [Cook's Bay Labs](https://cooksbaylabs.dev) project. See it live at
[simcoelocal.com](https://simcoelocal.com/).

- [Features](#features)
- [Install](#install)
- [What each version includes](#what-each-version-includes)
- [Guides](#guides)

---

## Features

Features marked *optional* are switched off until you turn them on.

### The picture

- **Up to 4K.** Streams at 1440p by default; 1080p and 4K are a setting away.
- **Fills the frame.** A 4:3 camera is zoomed and cropped to 16:9, or letterboxed if you prefer.
- **Uses the graphics chip.** With Intel graphics the whole job (reading the camera, scaling,
  overlays and encoding) runs on the GPU, so the processor stays nearly idle. Without one it
  runs on the CPU.
- **Sound your way.** Silent, the camera's own sound, or a playlist of your MP3 files.

### Overlays

- **Live weather.** Temperature, conditions and wind for your location, from Open-Meteo. No key needed.
- **Weather warnings.** Environment Canada and US National Weather Service alerts appear on
  screen by severity. Several alerts stack, and the most serious ones flash red.
- **Sponsor logos.** Two logo spots with separate day and night sets that switch at real
  sunrise and sunset. Each logo can have run dates, and you get a count of how often and how
  long it was shown, with a CSV report for the advertiser.
- **Lake facts and trivia** *(optional)*. Facts, legends and quizzes about your lake, written
  by Google Gemini and fact-checked before they are kept. It builds a saved library once and
  tops it up about monthly, with daily and lifetime spending limits.
- **Drag-and-drop layout.** Move, resize or hide any overlay on a model of the screen, with
  a guide showing what phone viewers will see.

### Scenes

- **Scenes.** Put a full-screen "away" picture on air in place of the camera whenever you
  like. Switching takes about a second and never interrupts the YouTube stream.
- **Timetable** *(optional)*. Show a scene at a clock time or at sunrise and sunset, for
  example "closed for the evening" after dark.
- **Home Assistant** *(optional)*. Rules based on who is home decide what is on air. Camera
  and stream problems arrive in Home Assistant as events, and an Away switch, a scene
  selector and health sensors appear through MQTT.

### YouTube

- **Broadcast controls.** Start and stop the stream, choose who can watch (public, unlisted
  or private) and see the viewer count, all from the admin page.
- **Vertical 9:16 stream** *(optional)*. A second YouTube broadcast for phones, cut from the
  centre of the same picture with the overlays included, with its own stream key.
- **Weather alert titles** *(optional)*. While a weather alert is in force the broadcast
  title names it, then returns to normal when the alert ends.
- **Sunrise rollover** *(optional)*. A fresh YouTube broadcast each morning, so every day is
  its own video. The new broadcast is live before the old one ends, so the stream never drops.
- **Chat game and `!links`** *(optional)*. Viewers answer the trivia quizzes in the YouTube
  chat, with a leaderboard on screen. Typing `!links` gets your line of links as a reply.
- **Send it elsewhere too** *(optional)*. The same stream can go to Facebook, Twitch or any
  other RTMP destination. A destination that fails cannot take YouTube down with it.
- **Snapshot link** *(optional)*. A still picture of the camera at a public address,
  refreshed every few minutes, for webcam maps such as Windy. It can carry a text label or
  a sponsor logo.

### Staying on air

- **Camera-failure scene.** If the camera goes away or its picture becomes unusable, a
  "technical difficulties" scene goes on air within seconds and the camera returns by itself
  when it is back. YouTube keeps receiving video the whole time.
- **Automatic recovery.** The app checks with YouTube that the broadcast is really live.
  If YouTube is stuck on "Preparing stream", it presses Go Live for you, restarts the stream
  when that is what it takes, and creates a new broadcast if there is none. This covers the
  vertical broadcast as well.
- **Frozen-stream and GPU checks.** A stream that has stalled, or a graphics chip that has
  stopped decoding properly, is noticed and restarted.
- **Hide during outages** *(optional)*. The broadcast can go unlisted while the
  camera-failure scene is showing and return to public afterwards.
- **Discord alerts** *(optional)*. A message when the stream goes offline and when it recovers.

### Admin page

- **Works on a phone.** Light and dark, following your device.
- **See what viewers see.** A live preview of the picture with its overlays, next to the real
  YouTube player.
- **A timeline of events.** When the camera dropped, when the stream restarted and why, with
  graphs of the stream's health.
- **Troubleshooting built in.** A connection test that says which part is failing, a view
  of what YouTube sees, and the logs.
- **Proper login.** A login page with a lockout after repeated wrong tries.
- **Keys kept safe.** Stream keys and passwords are stored in one protected file and never
  appear in logs, process lists or the admin page.

---

## Install

You need a camera with an RTSP stream and a YouTube channel with live streaming switched on
(YouTube can take up to 24 hours to activate it the first time). The
[Keys guide](docs/keys.md) explains how to get the YouTube stream key and the optional keys.

### Docker and Unraid

The most complete version, and the one that has been streaming around the clock.

```yaml
services:
  vantagecam:
    image: ghcr.io/mcgeaverbeaver/vantagecamlive:latest
    container_name: vantagecam
    devices:
      - /dev/dri:/dev/dri        # Intel graphics; remove this line if there is none
    environment:
      - PUID=99
      - PGID=100
      - WEATHER_LAT=44.25
      - WEATHER_LON=-79.50
      - WEATHER_LOCATION=My Town
      - WEATHER_TIMEZONE=America/Toronto
    volumes:
      - ./vantagecam:/config
    ports:
      - 9999:9999                # admin page
    restart: unless-stopped
```

Start it, open `http://<host>:9999/`, and enter the camera address and the YouTube stream key
under **Settings → Keys & passwords**. The first start writes a generated admin password to
`secrets.json` in the config folder. On Unraid, use the template `my-VantageCamLive.xml`.

Full details, every setting and troubleshooting: **[Docker and Unraid guide](docs/docker.md)**.

### Windows

An installer with a setup wizard that finds your camera and tests the PC's graphics card.
The stream then starts with Windows. See the **[Windows user guide](docs/windows.md)**.

There is no public download yet. Until a release carries the installer, test builds are on
the [Windows installer builds](https://github.com/McGeaverBeaver/VantageCamLive/actions/workflows/windows-build.yml)
page, which needs a free GitHub account.

### Raspberry Pi and Linux

One command in a terminal, then finish setup from your phone at the address it prints:

```bash
curl -fsSL https://raw.githubusercontent.com/McGeaverBeaver/VantageCamLive/main/install.sh | sudo bash
```

See the **[Linux and Raspberry Pi guide](docs/linux-install.md)**. The installer is tested
automatically on x86-64 and arm64, but has not yet been tried on a real Raspberry Pi.

---

## What each version includes

The Docker image has every feature above. The Windows and Linux installs run a newer
rewrite of the app that is still catching up and has had far less real-world use.

| | Docker / Unraid | Windows, Raspberry Pi and Linux installs |
|:--|:--|:--|
| Weather, warnings, sponsors, lake facts, chat game | Yes | Yes |
| Scenes, timetable, Home Assistant, MQTT | Yes | Yes |
| Camera-failure scene and automatic recovery of the main broadcast | Yes | Yes |
| Sending to other destinations, Discord alerts | Yes | Yes |
| Setup wizard | No | Yes |
| Graphics cards | Intel (VAAPI) | NVIDIA, AMD, Intel |
| Vertical 9:16 stream and its automatic recovery | Yes | Not yet |
| Weather alert titles, sunrise rollover | Yes | Not yet |
| Snapshot link, `!links` in chat | Yes | Not yet |
| Check for a graphics chip that stops decoding | Yes | Not yet |

---

## Guides

| Guide | What it covers |
|:--|:--|
| [Docker and Unraid](docs/docker.md) | Quick start, Compose examples, keys and passwords, every setting, the API, troubleshooting |
| [Windows user guide](docs/windows.md) | Install, the setup wizard and everyday tasks |
| [Linux and Raspberry Pi](docs/linux-install.md) | The one-command installer, day-to-day commands, Raspberry Pi notes |
| [Keys guide](docs/keys.md) | Every key the app can use, what it unlocks and how to get it |
| [Reset your password](docs/reset-password.md) | For Windows, Linux and Docker |
| [For developers](docs/go-rewrite.md) | How the rewrite maps to the original, and [how to contribute](CONTRIBUTING.md) |

## Support

Questions and problems: [open an issue](https://github.com/McGeaverBeaver/VantageCamLive/issues).
Never post keys or passwords.

## License

MIT. See [LICENSE](LICENSE). Copyright Cook's Bay Labs.
