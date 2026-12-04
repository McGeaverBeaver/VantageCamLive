#!/usr/bin/env bash
# VantageCam Live, by Cook's Bay Labs (https://cooksbaylabs.dev).
# Installer for Linux (Raspberry Pi OS, Debian, Ubuntu and
# other systemd distributions; arm64, armhf/armv7 and x86-64).
#
#   curl -fsSL https://raw.githubusercontent.com/McGeaverBeaver/VantageCamLive/main/install.sh | sudo bash
#
# Asks which port the admin page should use (80 unless you choose another),
# installs FFmpeg, VantageCam Live and MediaMTX, runs it as the "vantagecam"
# systemd service, opens it to your home network, and prints the address to
# open on your phone to finish setup. Running it again upgrades in place and
# keeps your settings.
#
# Options (after "bash -s --" when piped, e.g. "| sudo bash -s -- --port 8080"):
#   --port N        admin page port, no question asked
#   --yes           never ask; use the defaults (or the current port on upgrade)
#   --uninstall     remove the program and the service, keep the data folder
#   --purge         with --uninstall: also delete the data folder and the user
#   --dev           install the newest build from main instead of the release
#   --tarball FILE  install this vantagecam-linux-*.tar.gz (testing)
#   --no-deps       do not install packages (FFmpeg must already be there)
set -euo pipefail

REPO="McGeaverBeaver/VantageCamLive"
APP_DIR="/opt/vantagecamlive"
DATA_DIR="/var/lib/vantagecamlive"
SVC_USER="vantagecam"
SERVICE="vantagecam"
UNIT="/etc/systemd/system/${SERVICE}.service"
WRAPPER="/usr/local/bin/vantagecam"
MTX_VERSION="v1.22.1"   # same MediaMTX as the Docker image

PORT=""
ASSUME_YES=0
ACTION="install"
PURGE=0
CHANNEL="release"
TARBALL=""
DEPS=1

if [ -t 1 ]; then B=$'\e[1m'; G=$'\e[32m'; Y=$'\e[33m'; R=$'\e[31m'; N=$'\e[0m'; else B=""; G=""; Y=""; R=""; N=""; fi
say()  { printf '%s==>%s %s\n' "$G" "$N" "$*"; }
warn() { printf '%sWarning:%s %s\n' "$Y" "$N" "$*" >&2; }
die()  { printf '%sError:%s %s\n' "$R" "$N" "$*" >&2; exit 1; }

while [ $# -gt 0 ]; do
  case "$1" in
    --port) PORT="${2:-}"; shift ;;
    --port=*) PORT="${1#*=}" ;;
    --yes|-y) ASSUME_YES=1 ;;
    --uninstall) ACTION="uninstall" ;;
    --purge) PURGE=1 ;;
    --dev) CHANNEL="dev" ;;
    --tarball) TARBALL="${2:-}"; shift ;;
    --tarball=*) TARBALL="${1#*=}" ;;
    --no-deps) DEPS=0 ;;
    -h|--help) sed -n '2,24p' "$0" 2>/dev/null | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) die "unknown option: $1 (try --help)" ;;
  esac
  shift
done

[ "$(id -u)" -eq 0 ] || die "run this as root: curl -fsSL https://raw.githubusercontent.com/${REPO}/main/install.sh | sudo bash"
[ "$(uname -s)" = "Linux" ] || die "this installer is for Linux"
command -v systemctl >/dev/null && [ -d /run/systemd/system ] || die "systemd is required (it runs VantageCam Live as a service)"

# Questions are read from the terminal, so they work when the script itself
# arrives through a pipe.
TTY=""
if [ "$ASSUME_YES" -eq 0 ] && { : </dev/tty; } 2>/dev/null; then TTY=/dev/tty; fi
ask() { # ask "question" default -> REPLY
  REPLY="$2"
  if [ -n "$TTY" ]; then
    printf '%s%s%s [%s]: ' "$B" "$1" "$N" "$2" >"$TTY"
    IFS= read -r REPLY <"$TTY" || true
    REPLY="${REPLY:-$2}"
  fi
}

# ------------------------------------------------------------------ uninstall
if [ "$ACTION" = "uninstall" ]; then
  say "Stopping and removing the ${SERVICE} service"
  systemctl disable --now "$SERVICE" >/dev/null 2>&1 || true
  rm -f "$UNIT"; systemctl daemon-reload
  rm -rf "$APP_DIR" "$WRAPPER"
  if command -v ufw >/dev/null 2>&1; then
    # Delete our rules, highest number first so the others keep their numbers.
    for n in $(ufw status numbered 2>/dev/null | grep 'VantageCam Live' | sed -E 's/^\[ *([0-9]+)\].*/\1/' | sort -rn); do
      ufw --force delete "$n" >/dev/null || true
    done
  fi
  if [ "$PURGE" -eq 1 ]; then
    say "Deleting ${DATA_DIR} and the ${SVC_USER} user"
    rm -rf "$DATA_DIR"
    userdel "$SVC_USER" >/dev/null 2>&1 || true
  else
    say "Kept your settings and secrets in ${DATA_DIR} (add --purge to delete them)"
  fi
  say "VantageCam Live is uninstalled."
  exit 0
fi

# ------------------------------------------------------------------ platform
case "$(uname -m)" in
  aarch64|arm64) ARCH="arm64"; MTX_ARCH="arm64" ;;
  armv7l|armv8l) ARCH="armv7"; MTX_ARCH="armv7" ;;
  x86_64|amd64)  ARCH="amd64"; MTX_ARCH="amd64" ;;
  armv6l) die "this board (ARMv6: Raspberry Pi 1 or Zero) is too slow to stream video. A Raspberry Pi 4 or 5 is the minimum." ;;
  *) die "unsupported processor: $(uname -m)" ;;
esac
if [ "$ARCH" = "armv7" ] && [ "$(getconf LONG_BIT 2>/dev/null || echo 32)" = "32" ] && grep -q 'Raspberry Pi [45]' /proc/device-tree/model 2>/dev/null; then
  warn "this is a 32-bit system on a 64-bit Pi. It works, but the 64-bit Raspberry Pi OS is faster for video."
fi

UPGRADE=0
[ -x "$APP_DIR/vantagecam" ] && UPGRADE=1

# Current settings (on upgrade the port question defaults to today's port).
setting() { [ -f "$DATA_DIR/settings.env" ] && sed -n "s/^$1=//p" "$DATA_DIR/settings.env" | tail -1 | tr -d '"' || true; }

port_in_use() { # true when something other than our service (or its MediaMTX) listens on $1
  command -v ss >/dev/null 2>&1 || return 1
  local line
  line="$(ss -Hltnp "sport = :$1" 2>/dev/null || true)"
  [ -n "$line" ] && ! printf '%s' "$line" | grep -qE '"(vantagecam|mediamtx)"'
}

# ------------------------------------------------------------------ port
DEFAULT_PORT="$(setting ADMIN_PORT)"; DEFAULT_PORT="${DEFAULT_PORT:-80}"
if [ -z "$PORT" ]; then
  while :; do
    ask "Port for the admin page" "$DEFAULT_PORT"
    PORT="$REPLY"
    if ! [[ "$PORT" =~ ^[0-9]+$ ]] || [ "$PORT" -lt 1 ] || [ "$PORT" -gt 65535 ]; then
      warn "\"$PORT\" is not a port number (1-65535)"; PORT=""
    elif port_in_use "$PORT"; then
      warn "port $PORT is already used by another program on this machine: $(ss -Hltnp "sport = :$PORT" | grep -o 'users:(("[^"]*' | head -1 | cut -d'"' -f2)"
      PORT=""
    fi
    if [ -n "$PORT" ]; then break; fi
    [ -n "$TTY" ] || die "pick a free port with --port N"
    DEFAULT_PORT=8080
  done
else
  [[ "$PORT" =~ ^[0-9]+$ ]] && [ "$PORT" -ge 1 ] && [ "$PORT" -le 65535 ] || die "--port must be 1-65535"
  port_in_use "$PORT" && die "port $PORT is already used by another program on this machine; choose another with --port"
fi
for p in 1935 8554 8888 8889 9997 9998; do
  if [ "$p" -ne "$PORT" ] && port_in_use "$p"; then warn "port $p (used inside VantageCam Live for the video relay) is taken by another program"; fi
done
case "$PORT" in 1935|8554|8888|8889|9997|9998) die "port $PORT is used by VantageCam Live itself; pick another" ;; esac

# ------------------------------------------------------------------ packages
if [ "$DEPS" -eq 1 ]; then
  say "Installing FFmpeg and fonts"
  if command -v apt-get >/dev/null; then
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends ffmpeg fonts-dejavu-core ca-certificates curl tar >/dev/null
    # Hardware video drivers where the distribution has them (Intel/AMD on x86).
    if [ "$ARCH" = "amd64" ]; then
      apt-get install -y -qq --no-install-recommends mesa-va-drivers >/dev/null 2>&1 || true
      apt-get install -y -qq --no-install-recommends intel-media-va-driver >/dev/null 2>&1 || true
    fi
  elif command -v dnf >/dev/null; then
    dnf install -y -q ffmpeg dejavu-sans-fonts ca-certificates curl tar || \
      die "FFmpeg is not in your enabled repositories; enable RPM Fusion and run this again"
  elif command -v pacman >/dev/null; then
    pacman -Sy --noconfirm --needed ffmpeg ttf-dejavu ca-certificates curl tar >/dev/null
  elif command -v zypper >/dev/null; then
    zypper -q install -y ffmpeg dejavu-fonts ca-certificates curl tar
  else
    command -v ffmpeg >/dev/null || die "install FFmpeg with your package manager, then run this again"
  fi
fi
for t in ffmpeg ffprobe curl tar sha256sum; do command -v "$t" >/dev/null || die "$t is missing"; done

# ------------------------------------------------------------------ download
WORK="$(mktemp -d)"; trap 'rm -rf "$WORK"' EXIT
ASSET="vantagecam-linux-${ARCH}.tar.gz"
fetch() { curl -fsSL --retry 3 --connect-timeout 15 -o "$2" "$1"; }

if [ -n "$TARBALL" ]; then
  cp "$TARBALL" "$WORK/$ASSET"
  FROM="$TARBALL"
else
  got=0
  if [ "$CHANNEL" = "release" ]; then
    base="https://github.com/${REPO}/releases/latest/download"
    if fetch "$base/$ASSET" "$WORK/$ASSET" 2>/dev/null; then got=1; FROM="latest release"; fi
  fi
  if [ "$got" -eq 0 ]; then
    [ "$CHANNEL" = "release" ] && say "No release has a Linux build yet; using the newest build from main"
    base="https://github.com/${REPO}/releases/download/dev"
    fetch "$base/$ASSET" "$WORK/$ASSET" || die "could not download $ASSET"
    FROM="newest build from main"
  fi
  say "Downloaded VantageCam Live (${FROM}, ${ARCH})"
  if fetch "$base/SHA256SUMS" "$WORK/SHA256SUMS"; then
    (cd "$WORK" && grep " ${ASSET}\$" SHA256SUMS | sha256sum -c --quiet -) || die "checksum mismatch for $ASSET"
  else
    die "could not download the checksums"
  fi
fi
mkdir -p "$WORK/pkg"
tar -xzf "$WORK/$ASSET" -C "$WORK/pkg"
[ -x "$WORK/pkg/vantagecam" ] || die "$ASSET does not contain the vantagecam program"
"$WORK/pkg/vantagecam" version >/dev/null || die "the downloaded program does not run on this machine"

MTX_HAVE="$(cat "$APP_DIR/mediamtx.version" 2>/dev/null || true)"
if [ "$MTX_HAVE" != "$MTX_VERSION" ] || [ ! -x "$APP_DIR/mediamtx" ]; then
  say "Downloading MediaMTX ${MTX_VERSION}"
  fetch "https://github.com/bluenviron/mediamtx/releases/download/${MTX_VERSION}/mediamtx_${MTX_VERSION}_linux_${MTX_ARCH}.tar.gz" "$WORK/mtx.tar.gz" \
    || die "could not download MediaMTX"
  mkdir -p "$WORK/mtx" && tar -xzf "$WORK/mtx.tar.gz" -C "$WORK/mtx"
  [ -x "$WORK/mtx/mediamtx" ] || die "MediaMTX download is incomplete"
fi

# ------------------------------------------------------------------ user and files
if ! id "$SVC_USER" >/dev/null 2>&1; then
  say "Creating the ${SVC_USER} user"
  useradd --system --home-dir "$DATA_DIR" --no-create-home --shell /usr/sbin/nologin "$SVC_USER" 2>/dev/null || \
    useradd --system --home-dir "$DATA_DIR" --no-create-home --shell /sbin/nologin "$SVC_USER"
fi
# GPU and video devices (hardware encoding on Intel/AMD, the Pi's encoder).
for g in video render; do getent group "$g" >/dev/null && usermod -aG "$g" "$SVC_USER"; done

if [ "$UPGRADE" -eq 1 ]; then say "Stopping VantageCam Live for the upgrade"; systemctl stop "$SERVICE" 2>/dev/null || true; fi

install -d -m 0755 "$APP_DIR" "$APP_DIR/licenses"
install -m 0755 "$WORK/pkg/vantagecam" "$APP_DIR/vantagecam.new" && mv -f "$APP_DIR/vantagecam.new" "$APP_DIR/vantagecam"
cp -f "$WORK"/pkg/licenses/* "$APP_DIR/licenses/" 2>/dev/null || true
if [ -d "$WORK/mtx" ]; then
  install -m 0755 "$WORK/mtx/mediamtx" "$APP_DIR/mediamtx"
  cp -f "$WORK/mtx/LICENSE" "$APP_DIR/licenses/MediaMTX-LICENSE.txt" 2>/dev/null || true
  echo "$MTX_VERSION" >"$APP_DIR/mediamtx.version"
fi
# install.sh stays on the box for --uninstall. It is written to a new file
# and renamed, because bash may still be reading this very file.
SELF="${BASH_SOURCE[0]:-}"
if [ -f "$SELF" ]; then
  if ! [ "$SELF" -ef "$APP_DIR/install.sh" ]; then
    install -m 0755 "$SELF" "$APP_DIR/install.sh.new" && mv -f "$APP_DIR/install.sh.new" "$APP_DIR/install.sh"
  fi
elif fetch "https://raw.githubusercontent.com/${REPO}/main/install.sh" "$APP_DIR/install.sh.new"; then
  chmod 0755 "$APP_DIR/install.sh.new" && mv -f "$APP_DIR/install.sh.new" "$APP_DIR/install.sh"
fi

install -d -m 0750 -o "$SVC_USER" -g "$SVC_USER" "$DATA_DIR"

# "vantagecam" on the command line runs as the service user on the same data.
cat >"$WRAPPER" <<EOF
#!/bin/sh
# VantageCam Live command line (installed by install.sh).
export VANTAGECAM_CONFIG_DIR="$DATA_DIR"
export VANTAGECAM_RUNTIME_DIR="/run/$SERVICE"
case "\$1" in
  uninstall) shift; exec sudo "$APP_DIR/install.sh" --uninstall "\$@" ;;
  upgrade|update) shift; exec sh -c 'curl -fsSL https://raw.githubusercontent.com/$REPO/main/install.sh | sudo bash -s -- "\$@"' sh "\$@" ;;
  logs) shift; exec journalctl -u $SERVICE -n 200 -f "\$@" ;;
  restart|start|stop|status) exec sudo systemctl "\$1" $SERVICE ;;
esac
if [ "\$(id -un)" = "$SVC_USER" ]; then exec "$APP_DIR/vantagecam" "\$@"; fi
if [ "\$(id -u)" = 0 ]; then exec runuser -u "$SVC_USER" -- "$APP_DIR/vantagecam" "\$@"; fi
exec sudo "\$0" "\$@"
EOF
chmod 0755 "$WRAPPER"

# ------------------------------------------------------------------ settings
set_setting() { # key value: replace or add one line in settings.env
  local f="$DATA_DIR/settings.env"
  touch "$f"
  if grep -q "^$1=" "$f"; then sed -i "s|^$1=.*|$1=$2|" "$f"; else echo "$1=$2" >>"$f"; fi
}
if [ ! -f "$DATA_DIR/settings.env" ]; then
  cat >"$DATA_DIR/settings.env" <<'EOF'
# VantageCam Live settings, one NAME=value per line. The setup wizard
# writes this file; edit it by hand if you like, then restart the service
# (sudo systemctl restart vantagecam).
# Secrets (keys, passwords, the camera address) live in secrets.json, never here.
EOF
  # Headless box: reachable from phones on the home network, setup wizard on.
  set_setting ADMIN_BIND 0.0.0.0
  set_setting AUDIO_API_BIND 127.0.0.1:9998
  set_setting FIREWALL_MODE lan
fi
set_setting ADMIN_PORT "$PORT"
grep -q '^SETUP_WIZARD=' "$DATA_DIR/settings.env" || set_setting SETUP_WIZARD true
chown "$SVC_USER:$SVC_USER" "$DATA_DIR/settings.env"; chmod 0640 "$DATA_DIR/settings.env"

# ------------------------------------------------------------------ service
cat >"$UNIT" <<EOF
[Unit]
Description=VantageCam Live (Cook's Bay Labs)
Documentation=https://github.com/${REPO}
After=network-online.target
Wants=network-online.target

[Service]
User=${SVC_USER}
Group=${SVC_USER}
Environment=VANTAGECAM_CONFIG_DIR=${DATA_DIR}
Environment=VANTAGECAM_RUNTIME_DIR=/run/${SERVICE}
RuntimeDirectory=${SERVICE}
RuntimeDirectoryMode=0700
WorkingDirectory=${DATA_DIR}
ExecStart=${APP_DIR}/vantagecam run
# The setup wizard restarts the service to apply new settings.
Restart=always
RestartSec=3
TimeoutStopSec=20
# Lets the admin page use port 80 without running as root.
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
ProtectSystem=full
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable "$SERVICE" >/dev/null 2>&1

# Firewall: when ufw is on, let the home network (private addresses only) in.
if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q '^Status: active'; then
  say "Allowing port $PORT from your home network in ufw"
  for net in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16; do
    ufw allow from "$net" to any port "$PORT" proto tcp comment 'VantageCam Live' >/dev/null
  done
fi

say "Starting VantageCam Live"
systemctl restart "$SERVICE"
ok=0
for _ in $(seq 1 60); do
  if curl -fsS -o /dev/null --max-time 2 "http://127.0.0.1:${PORT}/api/health"; then ok=1; break; fi
  sleep 1
done
if [ "$ok" -ne 1 ]; then
  journalctl -u "$SERVICE" -n 40 --no-pager >&2 || true
  die "VantageCam Live did not start. The log is above; run 'journalctl -u $SERVICE' for more."
fi

# ------------------------------------------------------------------ done
echo
printf '%s%s%s\n' "$G$B" "VantageCam Live $("$APP_DIR/vantagecam" version | awk '{print $NF}') is running." "$N"
echo
"$WRAPPER" setup-link | sed "s/^/  /"
echo
echo "  Manage it:  vantagecam status | restart | logs | upgrade | uninstall"
echo
echo "  Made by Cook's Bay Labs: https://cooksbaylabs.dev"
echo
