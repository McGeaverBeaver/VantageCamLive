# Linux and Raspberry Pi install

One command installs VantageCam Live (the Go version) as a systemd service on
a Raspberry Pi 4 or 5, any other arm64 board, 32-bit Raspberry Pi OS, or an
x86-64 PC running Debian, Ubuntu, Raspberry Pi OS, Fedora, Arch or openSUSE.

```bash
curl -fsSL https://raw.githubusercontent.com/McGeaverBeaver/VantageCamLive/main/install.sh | sudo bash
```

It asks one question, the port for the admin page (press Enter for 80), then:

1. installs FFmpeg and the DejaVu fonts with the system package manager;
2. downloads VantageCam Live for this processor (checked against
   `SHA256SUMS`) and MediaMTX, into `/opt/vantagecamlive`;
3. creates the `vantagecam` system user (in the `video` and `render` groups
   for hardware encoding) and the data folder `/var/lib/vantagecamlive`;
4. starts the `vantagecam` service (starts at boot, restarts if it stops,
   allowed to use port 80 without running as root);
5. opens the admin page to the home network (`ADMIN_BIND=0.0.0.0`; with ufw
   on, it allows the port from private addresses only);
6. prints the address to open on your phone, with a one-time setup code:

```
VantageCam Live 1.0.0 is running.

  Finish setup from a phone or laptop on the same network. Open:
    http://192.168.1.50/setup?code=ABCDE-FGHJK
    http://raspberrypi.local/setup?code=ABCDE-FGHJK
  Setup code: ABCDE-FGHJK (works until you create the admin login)
```

The setup wizard (camera, YouTube key, quality, encoder test, weather) starts
by creating the admin login. Until then only a browser with the setup code
can open it; ten wrong codes block that address for ten minutes, and the code
is deleted once the login exists. Lost it? `sudo vantagecam setup-link`
prints it again.

## Options

Pass options after `bash -s --` when piping, for example
`curl -fsSL .../install.sh | sudo bash -s -- --port 8080`.

| Option | |
|---|---|
| `--port N` | admin page port, no question |
| `--yes` | no questions (port 80, or the current port on upgrade) |
| `--dev` | newest build from main instead of the latest release |
| `--uninstall` | remove the program and service, keep the data |
| `--uninstall --purge` | also delete the data folder and the user |
| `--tarball FILE` | install a local `vantagecam-linux-*.tar.gz` |
| `--no-deps` | do not install packages |

Until a tagged release carries Linux builds, the installer uses the `dev`
pre-release, which CI refreshes from every push to main.

## Day to day

| Command | |
|---|---|
| `vantagecam status` / `restart` / `stop` / `start` | the service |
| `vantagecam logs` | follow the log (`journalctl -u vantagecam`) |
| `vantagecam upgrade` | run the installer again: newest version, same settings |
| `vantagecam uninstall` | remove it (data kept) |
| `vantagecam setup-link` | the admin page address (with the setup code before the first login) |
| `vantagecam secrets status` | secrets, masked |

The `vantagecam` command runs as the service user on the service's data, so
anything it writes stays readable by the service.

## Files

| Path | |
|---|---|
| `/opt/vantagecamlive/` | `vantagecam`, `mediamtx`, `install.sh`, licenses |
| `/var/lib/vantagecamlive/` | the config folder: `settings.env`, `secrets.json`, sponsors, scenes, logs, the same files as `/config` in Docker |
| `/etc/systemd/system/vantagecam.service` | the service |
| `/usr/local/bin/vantagecam` | the command above |

Settings work as on Windows: `settings.env` holds the same names as the
Docker variables, a real environment variable still wins, and secrets never
go in that file. Moving from Docker: stop the container and copy its `/config`
folder into `/var/lib/vantagecamlive` (`sudo chown -R vantagecam:vantagecam`
afterwards), keeping the new `settings.env` lines for the port and bind.

## Raspberry Pi notes

- Use the 64-bit Raspberry Pi OS (Lite is fine). ARMv6 boards (Pi 1, Zero) are
  refused: they cannot encode video fast enough.
- A Pi 5 has no H.264 encoder and a Pi 4's only does 1080p, so VantageCam Live
  encodes on the CPU (x264) there. Pick 1080p at 30 fps in the setup wizard
  and use its encoder speed test.
- An Intel or AMD PC uses VAAPI (the installer adds the drivers on Debian and
  Ubuntu); an NVIDIA card needs the NVIDIA driver installed first.

## More help

- [Keys guide](keys.md): how to get each key and what it unlocks.
- [Reset your password](reset-password.md#linux): when you cannot log in to the admin page.
- [All guides](README.md).
