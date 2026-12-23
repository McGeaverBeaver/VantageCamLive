#!/bin/bash

# ==============================================================================
#  USER PERMISSIONS
# ==============================================================================
PUID="${PUID:-0}"
PGID="${PGID:-0}"

if [ "$PUID" != "0" ] && [ "$(id -u)" = "0" ]; then
    echo "[init] Setting up permissions for PUID=$PUID PGID=$PGID"
    EXISTING_GROUP=$(getent group "$PGID" 2>/dev/null | cut -d: -f1)
    if [ -n "$EXISTING_GROUP" ]; then GROUP_NAME="$EXISTING_GROUP"; else addgroup -g "$PGID" abc 2>/dev/null || true; GROUP_NAME="abc"; fi
    EXISTING_USER=$(getent passwd "$PUID" 2>/dev/null | cut -d: -f1)
    if [ -n "$EXISTING_USER" ]; then USER_NAME="$EXISTING_USER"; else adduser -D -u "$PUID" -G "$GROUP_NAME" -h /config -s /bin/bash abc 2>/dev/null || true; USER_NAME="abc"; fi
    chown -R "$PUID:$PGID" /config 2>/dev/null || true
    echo "[init] Running as UID:$PUID GID:$PGID"
    exec su-exec "$PUID:$PGID" "$0" "$@"
fi

# ==============================================================================
#  SECRETS  (see README "Secrets")
# ==============================================================================
# No credential is ever passed on a command line (anything that lists host
# processes can read argv), printed, or kept in this shell. They live in
# /config/secrets.json (chmod 600) or Docker secrets; secrets_store.py is the
# only reader. FFmpeg sees loopback relay URLs only:
#   camera : rtsp://127.0.0.1:8554/cam        (MediaMTX pulls the real camera)
#   output : rtmp://127.0.0.1:1935x/vcl/<tok> (rtmp_relay.py adds the real key)
WORKDIR="/config"
RUNTIME_DIR="${VANTAGECAM_RUNTIME_DIR:-/tmp/vantagecam}"
export VANTAGECAM_RUNTIME_DIR="$RUNTIME_DIR"
# Move secrets still passed as plain container variables into the store, then
# re-exec this script without them. A plain `unset` is not enough: bash keeps
# the original environment block, and every subshell it forks (all the
# supervisor loops below) would still expose it in /proc/<pid>/environ.
if [ -z "$VCL_ENV_SCRUBBED" ]; then
    _migrate_out=$(python3 /secrets_store.py migrate)
    _migrate_rc=$?
    _drop=()
    while IFS= read -r _l; do
        case "$_l" in
            "UNSET "*) [ "$_migrate_rc" = "0" ] && for _v in ${_l#UNSET }; do _drop+=(-u "$_v"); done ;;
            "") ;;
            *) python3 /redact.py <<< "$_l" ;;
        esac
    done <<< "$_migrate_out"
    # Older versions wrote the admin password into this file (it survives a restart)
    rm -f /tmp/mediamtx.yml
    # Older versions could leak credentials into these files - scrub them
    python3 /redact.py scrub "$WORKDIR"/*.log "$WORKDIR"/events.jsonl "$WORKDIR"/supervisor_state.json \
        "$WORKDIR"/watchdog_state.json "$WORKDIR"/ffmpeg_progress.txt 2>/dev/null
    # Only variable NAMES appear on this command line
    exec env "${_drop[@]}" VCL_ENV_SCRUBBED=1 /bin/bash "$0" "$@"
fi

umask 077
mkdir -p "$RUNTIME_DIR" && chmod 700 "$RUNTIME_DIR"
umask 022

# Every line this script and its children print goes through the redaction
# filter on its way to `docker logs` - defence in depth behind the per-source
# redaction below.
exec > >(python3 -u /redact.py) 2>&1

ADMIN_USER="${ADMIN_USER:-cam_admin}"

# Non-secret facts about the relays (and their config files rendered as a
# side effect): RTSP_HOST/PORT for health checks, CAMERA_INPUT_URL, the
# loopback publish URLs, HAS_YOUTUBE_KEY, ...
load_stream_facts() {
    local facts
    if facts=$(python3 /relays.py shell); then eval "$facts"; return 0; fi
    echo "[init] ERROR: could not render the relay configuration"
    return 1
}
# A container restart keeps /tmp: rotate the relay token every boot
rm -f "$RUNTIME_DIR/relay_token"
load_stream_facts
[ "$RTSP_CONFIGURED" = "true" ] || echo "[init] WARNING: no camera configured (RTSP_SOURCE / secret rtsp_source)."

HARDWARE_ACCEL="${HARDWARE_ACCEL:-true}"
VAAPI_DEVICE="${VAAPI_DEVICE:-/dev/dri/renderD128}"
# Camera decode + scale on the GPU too (not just the encode): "auto" probes the
# camera once and falls back to CPU decode if the GPU cannot decode it,
# "false" always decodes on the CPU. Only applies when HARDWARE_ACCEL is on.
HW_DECODE="${HW_DECODE:-auto}"
ENABLE_LOCAL_STREAM="${ENABLE_LOCAL_STREAM:-false}"
YOUTUBE_URL="${YOUTUBE_URL:-rtmp://a.rtmp.youtube.com/live2}"
YOUTUBE_BITRATE="${YOUTUBE_BITRATE:-4500k}"
YOUTUBE_WIDTH="${YOUTUBE_WIDTH:-2560}"
YOUTUBE_HEIGHT="${YOUTUBE_HEIGHT:-1440}"
SCALING_MODE="${SCALING_MODE:-fill}"
VIDEO_BITRATE="${VIDEO_BITRATE:-14M}"
VIDEO_FPS="${VIDEO_FPS:-30}"
WEATHER_ENABLED="${WEATHER_ENABLED:-true}"
ALERTS_UPDATE_INTERVAL="${ALERTS_UPDATE_INTERVAL:-900}"
SOFTWARE_PRESET="${SOFTWARE_PRESET:-faster}"
SOFTWARE_CRF="${SOFTWARE_CRF:-23}"
SCALE_ADS_TL="${SCALE_TL:-500}"
AD_ROTATE_TIMER_TL="${OVERLAYAD_ROTATE_TIMER:-30}"
SCALE_ADS_TR="${SCALE_TR:-400}"
TR_SHOW_SECONDS="${TR_SHOW_SECONDS:-20}"
TR_HIDE_SECONDS="${TR_HIDE_SECONDS:-300}"
DAY_START_HOUR="${DAY_START_HOUR:-6}"
DAY_END_HOUR="${DAY_END_HOUR:-20}"
ADS_BASE="/config/ads"
FLASH_ON_DURATION="${FLASH_ON_DURATION:-0.7}"
FLASH_OFF_DURATION="${FLASH_OFF_DURATION:-0.3}"
WATCHDOG_ENABLED="${WATCHDOG_ENABLED:-false}"
# Seconds to let the ingest drop a finished RTMP session before publishing
# again with the same stream key. Reconnecting the instant the old encoder
# dies races YouTube's teardown of the previous session.
RECONNECT_SETTLE_SECONDS="${RECONNECT_SETTLE_SECONDS:-3}"
# Keyframe interval in SECONDS (YouTube recommends 2, maximum 4). Enforced by
# time so it holds whatever frame rate the camera happens to deliver; -g alone
# is frame-based and drifts with the camera (at 5 fps "-g 60" is a 12s GOP,
# which YouTube flags and which delays going live).
KEYFRAME_SECONDS="${KEYFRAME_SECONDS:-2}"

# Day/night source: "sun" follows real sunrise/sunset for WEATHER_LAT/LON,
# "clock" keeps the fixed DAY_START_HOUR/DAY_END_HOUR schedule.
DAY_NIGHT_MODE="${DAY_NIGHT_MODE:-sun}"
DAY_NIGHT_FILE="$WORKDIR/day_night"

# Extra RTMP destinations (secret simulcast_urls) are relayed like YouTube;
# only their loopback URLs reach this script (RELAY_SIMULCAST_URLS).

if [ "$HAS_YOUTUBE_KEY" = "true" ] && [ "$ENABLE_LOCAL_STREAM" != "true" ]; then DIRECT_YOUTUBE_MODE="true"; else DIRECT_YOUTUBE_MODE="false"; fi

# Tells the Docker healthcheck whether a YouTube leg exists (it cannot read secrets)
if [ "$HAS_YOUTUBE_KEY" = "true" ]; then touch "$RUNTIME_DIR/youtube_leg"; else rm -f "$RUNTIME_DIR/youtube_leg"; fi

WEATHER_COMBINED="$WORKDIR/weather_combined.png"
WEATHER_COMBINED_FLASH="$WORKDIR/weather_combined_flash.png"
WEATHER_META="$WORKDIR/weather_combined_meta.txt"
WEATHER_LIST="$WORKDIR/weather_list.txt"
WEATHER_TEMP="$WORKDIR/weather_temp.png"
AD_FINAL_TL="$WORKDIR/current_ad_tl.png"
AD_TEMP_TL="$WORKDIR/temp_ad_tl.png"
AD_PLAYLIST_TL="$WORKDIR/ad_playlist_tl.txt"
AD_FINAL_TR="$WORKDIR/current_ad_tr.png"
AD_TEMP_TR="$WORKDIR/temp_ad_tr.png"
AD_PLAYLIST_TR="$WORKDIR/ad_playlist_tr.txt"
FACTS_LIST="$WORKDIR/facts_list.txt"   # Lake Facts & Trivia card (lake_facts.py)
FALLBACK_ENABLED="${FALLBACK_ENABLED:-true}"
FALLBACK_IMAGE="$WORKDIR/fallback.png"
# --- SCENES (the "away" cards that can take over without restarting FFmpeg) ---
SCENE_LAYER_LIST="$WORKDIR/scene_layer.txt"
PROGRAM_FILE="$WORKDIR/program_state"
# "live" = camera on air; anything else is a scene id covering the frame.
scene_on_air() { [ "$(cat "$PROGRAM_FILE" 2>/dev/null || echo live)" != "live" ]; }
STREAM_MODE_FILE="$WORKDIR/stream_mode"
MUSIC_DIR="$WORKDIR/music"
MUSIC_PLAYLIST="$WORKDIR/music_playlist.txt"

# --- HEARTBEAT MONITOR CONFIG ---
# The -progress file drives frozen-stream detection, the Docker healthcheck and
# the Admin WebUI stats; it is always on and its growth is capped by periodic
# truncation in the monitor loops.
FFMPEG_PROGRESS_FILE="$WORKDIR/ffmpeg_progress.txt"
FFMPEG_PROGRESS_ARG="-progress $FFMPEG_PROGRESS_FILE"
rm -f "$FFMPEG_PROGRESS_FILE"
touch "$FFMPEG_PROGRESS_FILE"

# --- FFMPEG STDERR LOG (viewable in the Admin WebUI) ---
FFMPEG_LOG="$WORKDIR/ffmpeg.log"
# Keep the log bounded: truncate when it grows past ~5MB
trim_ffmpeg_log() {
    if [ -f "$FFMPEG_LOG" ] && [ "$(wc -c < "$FFMPEG_LOG" 2>/dev/null || echo 0)" -gt 5242880 ]; then
        tail -c 1048576 "$FFMPEG_LOG" > "$FFMPEG_LOG.tmp" 2>/dev/null && mv -f "$FFMPEG_LOG.tmp" "$FFMPEG_LOG"
    fi
}

# --- WATCHDOG RESTART HOLD ---
# watchdog.py writes an epoch timestamp here before killing FFmpeg; we honor it
# so its exponential backoff actually delays the respawn (previously the loop
# restarted FFmpeg instantly, making the backoff a no-op).
RESTART_HOLD_FILE="$WORKDIR/restart_hold"

# --- BROADCAST PAUSE ---
# Created by the Admin WebUI "Stop Broadcast" button. While it exists the
# supervisor keeps FFmpeg stopped instead of respawning it, so Stop actually
# means stopped rather than "restarts in two seconds". Survives container
# restarts on purpose: a deliberately stopped stream should stay stopped.
STREAM_PAUSED_FILE="$WORKDIR/stream_paused"
is_paused() { [ -f "$STREAM_PAUSED_FILE" ]; }
honor_restart_hold() {
    local hold_until now wait_s
    hold_until=$(cat "$RESTART_HOLD_FILE" 2>/dev/null || echo 0)
    case "$hold_until" in (*[!0-9]*|"") hold_until=0;; esac
    now=$(date +%s)
    [ "$hold_until" -gt "$now" ] || { rm -f "$RESTART_HOLD_FILE"; return; }

    wait_s=$((hold_until - now))
    [ "$wait_s" -gt 900 ] && wait_s=900
    log "[Watchdog] Honoring restart hold: waiting ${wait_s}s before respawning FFmpeg."
    log "[Watchdog] Cancel it any time with: rm -f $RESTART_HOLD_FILE   (or 'Retry Now' in the WebUI)"
    # Sleep in short slices and re-check, so deleting the file cancels the wait
    # instead of leaving the operator staring at a 15-minute blackout.
    while [ -f "$RESTART_HOLD_FILE" ]; do
        now=$(date +%s)
        [ "$now" -ge "$hold_until" ] && break
        sleep 2
    done
    if [ ! -f "$RESTART_HOLD_FILE" ]; then log "[Watchdog] Restart hold cancelled - respawning now."; fi
    rm -f "$RESTART_HOLD_FILE"
}
rm -f "$RESTART_HOLD_FILE"
# Clear a stale PID file from a previous run: after a reboot the recorded PID
# may belong to an unrelated process that the audio API/watchdog would signal.
rm -f "$WORKDIR/youtube_restreamer.pid"

# --- OPERATOR NUDGE ---
# Touched by the WebUI ("Start"/"Retry now" while the encoder is between
# attempts). Any backoff sleep in the supervisor ends as soon as it appears,
# and the failure counters are reset, so the operator never has to sit out a
# two-minute wait they have already fixed the cause of.
RETRY_NOW_FILE="$WORKDIR/retry_now"
rm -f "$RETRY_NOW_FILE"

# --- SUPERVISOR STATE ---
# What the supervisor is doing right now, for the WebUI: "starting",
# "running", "retry_wait" (with the next attempt time and the last FFmpeg
# error), "stopped" or "fallback". Without this the dashboard could only say
# "STARTING..." for anything that was not running.
SUPERVISOR_STATE_FILE="$WORKDIR/supervisor_state.json"
CURRENT_MODE="normal"
write_supervisor_state() {
    local phase="$1" attempt="${2:-0}" next="${3:-0}" reason="$4" esc
    case "$attempt" in (*[!0-9]*|"") attempt=0;; esac
    case "$next" in (*[!0-9]*|"") next=0;; esac
    esc=${reason//\\/\\\\}
    esc=${esc//\"/\\\"}
    esc=${esc//[$'\001'-$'\037']/ }
    printf '{"phase":"%s","attempt":%s,"next_retry_at":%s,"reason":"%s","mode":"%s","updated":%s}\n' \
        "$phase" "$attempt" "$next" "$esc" "$CURRENT_MODE" "$(date +%s)" > "$SUPERVISOR_STATE_FILE.tmp" 2>/dev/null \
        && mv -f "$SUPERVISOR_STATE_FILE.tmp" "$SUPERVISOR_STATE_FILE" 2>/dev/null
}
# The most recent non-empty FFmpeg stderr line (already key-scrubbed), so the
# WebUI can show WHY the last attempt failed next to the retry countdown.
last_ffmpeg_error() {
    tail -n 30 "$FFMPEG_LOG" 2>/dev/null | grep -v '^[[:space:]]*$' | tail -n 1 | cut -c1-220
}

# Sleep up to $1 seconds, returning 1 early when the operator stops the
# broadcast or asks for a retry. Every backoff in the supervisor uses this.
wait_or_nudge() {
    local end=$(( $(date +%s) + ${1:-0} ))
    while [ "$(date +%s)" -lt "$end" ]; do
        if is_paused; then return 1; fi
        if [ -f "$RETRY_NOW_FILE" ]; then
            rm -f "$RETRY_NOW_FILE"
            log "[Control] Retry requested by operator - skipping the remaining wait."
            return 1
        fi
        sleep 1
    done
    return 0
}

# Stop an encoder the polite way: SIGTERM lets FFmpeg send the RTMP
# unpublish so the ingest closes the session cleanly, SIGKILL only if it
# does not go within $2 seconds. A SIGKILLed encoder leaves the session
# dangling on the ingest, and the next connection with the same key then
# collides with it.
stop_encoder() {
    local pid="$1" grace="${2:-5}" i=0
    [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null || return 0
    kill "$pid" 2>/dev/null
    while [ "$i" -lt "$grace" ]; do
        kill -0 "$pid" 2>/dev/null || return 0
        sleep 1; i=$((i+1))
    done
    kill -9 "$pid" 2>/dev/null
    sleep 1
    return 0
}

# Give the ingest a moment to drop the previous session before the next
# encoder publishes with the same key (see RECONNECT_SETTLE_SECONDS).
LAST_ENCODER_EXIT=""
note_encoder_exit() { LAST_ENCODER_EXIT=$(date +%s); }
settle_before_reconnect() {
    local since
    [ -n "$LAST_ENCODER_EXIT" ] || return 0
    since=$(( $(date +%s) - LAST_ENCODER_EXIT ))
    if [ "$since" -lt "$RECONNECT_SETTLE_SECONDS" ]; then
        sleep $((RECONNECT_SETTLE_SECONDS - since))
    fi
}
# A state file left by the previous run must not describe this one
write_supervisor_state "starting" 0 0 "Container booting"

# --- EVENT TIMELINE ---
# One JSON line per significant transition, read back by the Admin WebUI.
# Written straight from bash (no Python spawn) so it is cheap enough to call
# from the supervision loop.
EVENTS_FILE="$WORKDIR/events.jsonl"
record_event() {
    local etype="$1" level="$2" msg="$3" esc
    # Escape backslashes then quotes so the line is always valid JSON
    esc=${msg//\\/\\\\}
    esc=${esc//\"/\\\"}
    # Strip every control character (tabs, CR, newlines): a raw one makes the
    # line invalid JSON and would break the whole timeline reader.
    esc=${esc//[$'\001'-$'\037']/ }
    printf '{"ts":%s,"type":"%s","level":"%s","msg":"%s"}\n' \
        "$(date +%s)" "$etype" "$level" "$esc" >> "$EVENTS_FILE" 2>/dev/null
    # Keep it bounded without rewriting on every append
    if [ "$(wc -c < "$EVENTS_FILE" 2>/dev/null || echo 0)" -gt 307200 ]; then
        tail -n 2000 "$EVENTS_FILE" > "$EVENTS_FILE.tmp" 2>/dev/null && mv -f "$EVENTS_FILE.tmp" "$EVENTS_FILE"
    fi
}

# ==============================================================================
#  HEALTH CHECK FUNCTIONS
# ==============================================================================
check_rtsp_basic() {
    if timeout 2 bash -c "echo >/dev/tcp/$RTSP_HOST/$RTSP_PORT" 2>/dev/null; then return 0; else return 1; fi
}

# --- YouTube ingest reachability -------------------------------------------
# Parse the configured ingest URL once so failures can say *which* leg broke:
# an unreachable ingest host looks nothing like a dead camera, but both used to
# surface as the same anonymous "Startup attempt failed" line.
parse_youtube_endpoint() {
    local url="${YOUTUBE_URL:-}"
    local scheme="${url%%://*}"
    local rest="${url#*://}"
    rest="${rest%%/*}"
    YT_HOST="${rest%%:*}"
    if [[ "$rest" == *:* ]]; then YT_PORT="${rest##*:}"; else
        case "$scheme" in
            rtmps) YT_PORT=443 ;;
            rtmp)  YT_PORT=1935 ;;
            *)     YT_PORT=1935 ;;
        esac
    fi
    YT_SCHEME="$scheme"
    case "$YT_PORT" in (*[!0-9]*|"") YT_PORT=1935;; esac
}
parse_youtube_endpoint

# Build the FFmpeg output. With no simulcast targets this is the plain flv
# muxer exactly as before; with targets it becomes a tee fan-out where every
# leg carries onfail=ignore, so a dead Facebook/Twitch endpoint can never take
# the YouTube broadcast down with it.
# Targets are the loopback relay URLs, never the real ingest URL + key.
LAST_SIMULCAST_COUNT=-1
build_output_target() {
    OUTPUT_EXTRA=""
    if [ -n "$RELAY_SKIPPED" ]; then
        log "[Relay] WARNING: skipped destination(s) that are not rtmp:// or rtmps:// URLs: $RELAY_SKIPPED"
    fi
    if [ -z "$RELAY_SIMULCAST_URLS" ]; then
        OUTPUT_FORMAT="flv"
        OUTPUT_TARGET="$RELAY_YOUTUBE_URL"
        LAST_SIMULCAST_COUNT=0
        return
    fi
    local spec="" u count=0
    [ -n "$RELAY_YOUTUBE_URL" ] && spec="[f=flv:onfail=ignore]${RELAY_YOUTUBE_URL}"
    IFS=',' read -ra _urls <<< "$RELAY_SIMULCAST_URLS"
    for u in "${_urls[@]}"; do
        [ -z "$u" ] && continue
        spec="${spec:+${spec}|}[f=flv:onfail=ignore]${u}"
        count=$((count+1))
    done
    OUTPUT_FORMAT="tee"
    OUTPUT_TARGET="$spec"
    OUTPUT_EXTRA="-flags +global_header"
    if [ "$count" != "$LAST_SIMULCAST_COUNT" ]; then
        log "Simulcast enabled: YouTube + $count additional destination(s)"
        LAST_SIMULCAST_COUNT=$count
    fi
}
# Before every encoder launch: picks up a camera URL or key replaced in the
# WebUI (the relay configs are re-rendered) without a container restart.
refresh_stream_facts() {
    load_stream_facts >/dev/null || return 0
    build_output_target
    RTSP_INPUT_OPTS="$RTSP_INPUT_BASE -i $CAMERA_INPUT_URL"
}

check_youtube_ingest() {
    [ -n "$YT_HOST" ] || return 0
    timeout 5 bash -c "echo >/dev/tcp/$YT_HOST/$YT_PORT" 2>/dev/null
}

# Everything FFmpeg prints goes through the shared redaction helper before it
# reaches /config/ffmpeg.log or `docker logs` (masks rtsp://user:pass@ and
# rtmp(s)://host/app/KEY forms plus every stored secret verbatim). FFmpeg only
# ever holds loopback URLs now, so this is the second line of defence.
scrub_key() { python3 -u /redact.py; }

# --- GPU DECODE GUARD ---
# After a GPU hang the kernel can ban FFmpeg's GPU context: every picture then
# fails ("hardware accelerator failed to decode picture") but FFmpeg keeps
# running and its frame counter keeps advancing, so the stream stays live with
# a broken picture and none of the other checks notice. Only a new FFmpeg
# process decodes again. decode_guard.py sits in FFmpeg's stderr, records the
# failures in a state file and hides the repeats (about 45 lines a second,
# which pushed everything else out of the logs).
HWDEC_STATE_MAIN="$RUNTIME_DIR/hwdec_main.state"
HWDEC_STATE_RESTREAM="$RUNTIME_DIR/hwdec_restream.state"
decode_guard() { python3 -u /decode_guard.py filter "$1"; }
# 0 when the decoder behind state file $1 has failed on every picture for 10s+
hw_decode_stuck() { python3 /decode_guard.py check "$1" 2>/dev/null; }
# A new FFmpeg process normally has a working decoder again. Direct mode puts
# the BRB screen on air first and tests the GPU pipeline behind it, so the
# camera only comes back on a decoder that has just been seen working. A
# second fault within 15 minutes (or a failed test) moves the camera to CPU
# decode for a while, then the GPU gets another go. That pause doubles each
# time, up to 4 hours.
GPU_FAULT_TIMES=""
GPU_FAULT_COUNT=0
GPU_DECODE_HOLD_UNTIL=0
GPU_HOLD_MINUTES=30
GPU_RECOVERY=0
# Shortest time the BRB screen stays up for a decoder fault, so it never flashes
GPU_RECOVERY_MIN_SECONDS=10
gpu_decode_on_hold() { [ "$GPU_DECODE_HOLD_UNTIL" -gt "$(date +%s)" ]; }
# The hold has run out while the camera is still being decoded on the CPU
gpu_decode_hold_over() {
    [ "$GPU_DECODE_HOLD_UNTIL" -gt 0 ] && ! gpu_decode_on_hold
}
# CPU decode for GPU_HOLD_MINUTES ($1 = why, for the log)
gpu_decode_start_hold() {
    GPU_DECODE_HOLD_UNTIL=$(( $(date +%s) + GPU_HOLD_MINUTES * 60 ))
    COMPOSITE_DECIDED=0
    GPU_FAULT_TIMES=""
    log "[GPU] $1 - decoding the camera on the CPU for ${GPU_HOLD_MINUTES} minutes, then trying the GPU again"
    record_event "gpu_decode_fault" "error" "$1 - camera decoded on the CPU for ${GPU_HOLD_MINUTES} minutes"
    GPU_HOLD_MINUTES=$((GPU_HOLD_MINUTES * 2)); [ "$GPU_HOLD_MINUTES" -gt 240 ] && GPU_HOLD_MINUTES=240
}
# Call when hw_decode_stuck fired for the camera decoder ($1 = its detail
# text). Sets GPU_FAULT_COUNT to the faults of the last 15 minutes.
note_gpu_decode_fault() {
    local now t kept="" n=0
    now=$(date +%s)
    for t in $GPU_FAULT_TIMES $now; do
        [ $((now - t)) -le 900 ] && { kept="$kept $t"; n=$((n+1)); }
    done
    GPU_FAULT_TIMES="$kept"
    GPU_FAULT_COUNT=$n
    log "[GPU] Hardware decoder stopped working ($1) - the picture is broken"
    record_event "gpu_decode_fault" "warn" "GPU video decoder stopped working (broken picture)"
}
# After a fault, without the BRB screen (fallback off, MediaMTX mode): the
# restart itself is the cure; a repeat goes to CPU decode.
gpu_fault_plain_restart() {
    if [ "$GPU_FAULT_COUNT" -ge 2 ]; then
        gpu_decode_start_hold "GPU video decoder failed $GPU_FAULT_COUNT times in 15 minutes"
    else
        log "[GPU] Restarting the encoder to get a working decoder"
    fi
}
# With the BRB screen on air after a fault: decide how the camera comes back.
gpu_recovery_decide() {
    if [ "$GPU_FAULT_COUNT" -ge 2 ]; then
        gpu_decode_start_hold "GPU video decoder failed $GPU_FAULT_COUNT times in 15 minutes"
    elif probe_camera_size && probe_mode "$COMPOSITE_MODE"; then
        log "[GPU] The GPU pipeline passed its test - returning to the camera on the GPU"
    else
        gpu_decode_start_hold "GPU pipeline failed its test after the decoder fault"
    fi
}

# The camera relay is "ready" when MediaMTX has the camera connected: an RTSP
# DESCRIBE on the loopback path answers 200 (404 while the camera is down or
# rejects the credentials). Pure bash, no credentials involved.
camera_relay_ready() {
    [ "$CAMERA_RELAY" = "true" ] || return 0
    timeout 3 bash -c 'exec 3<>/dev/tcp/127.0.0.1/8554 || exit 1
        printf "DESCRIBE rtsp://127.0.0.1:8554/cam RTSP/1.0\r\nCSeq: 1\r\nAccept: application/sdp\r\n\r\n" >&3
        IFS= read -r l <&3; case "$l" in "RTSP/1.0 200"*) exit 0;; *) exit 1;; esac' 2>/dev/null
}
# Any loopback MediaMTX path that currently has a publisher (DESCRIBE -> 200)
rtsp_path_ready() {
    timeout 3 bash -c 'exec 3<>/dev/tcp/127.0.0.1/8554 || exit 1
        printf "DESCRIBE rtsp://127.0.0.1:8554/%s RTSP/1.0\r\nCSeq: 1\r\nAccept: application/sdp\r\n\r\n" "$1" >&3
        IFS= read -r l <&3; case "$l" in "RTSP/1.0 200"*) exit 0;; *) exit 1;; esac' _ "$1" 2>/dev/null
}
# Camera usable end to end: reachable on TCP AND served by the relay.
camera_ready() { check_rtsp_basic && camera_relay_ready; }
# After the camera comes back, MediaMTX needs a few seconds to re-pull it;
# launching FFmpeg before that would look like a failed start.
wait_camera_relay() {
    local i=0
    [ "$CAMERA_RELAY" = "true" ] || return 0
    check_rtsp_basic || return 1
    while [ "$i" -lt "${1:-15}" ]; do
        camera_relay_ready && return 0
        sleep 1; i=$((i+1))
    done
    return 1
}
check_rtsp_robust() {
    if ! check_rtsp_basic; then return 1; fi
    if timeout 10 ffprobe -v error -rtsp_transport tcp -buffer_size 2097152 -i "$CAMERA_INPUT_URL" -t 1 -f null - 2>/dev/null; then return 0; else return 1; fi
}

# ==============================================================================
#  HELPER FUNCTIONS
# ==============================================================================
log() { echo "[$(date '+%Y-%m-%d %H:%M:%S')] $1"; }
cleanup() { log "Shutting down..."; pkill -P $$ 2>/dev/null; pkill -f "watchdog.py" 2>/dev/null; exit 0; }
trap cleanup SIGTERM SIGINT

check_vaapi() {
    if [ "$HARDWARE_ACCEL" = "true" ]; then
        if [ ! -e "$VAAPI_DEVICE" ]; then log "WARNING: VAAPI device not found. Using software."; HARDWARE_ACCEL="false"; return 1; fi
        if ! ffmpeg -hide_banner -init_hw_device vaapi=va:$VAAPI_DEVICE -f lavfi -i nullsrc=s=64x64:d=1 -vf 'format=nv12,hwupload' -c:v h264_vaapi -f null - 2>/dev/null; then
            log "WARNING: VAAPI test failed. Using software."; HARDWARE_ACCEL="false"; return 1;
        fi
        log "VAAPI hardware acceleration enabled on $VAAPI_DEVICE"; return 0;
    else log "Software encoding mode"; return 1; fi
}

# kbps integer from "14500k" / "14M" / "14500000"
to_kbps() {
    local v="${1,,}"
    case "$v" in
        *k) echo "${v%k}" ;;
        *m) echo "$(( ${v%m} * 1000 ))" ;;
        *)  echo "$(( v / 1000 ))" ;;
    esac
}

# Rate control for every YouTube-bound h264_vaapi encode, set explicitly
# rather than left to "auto". QVBR (quality-targeted, capped at the bitrate)
# keeps detail on easy scenes instead of letting the bitrate collapse; drivers
# without QVBR get VBR at ~83% of the cap. Best-quality preset, High profile,
# 2 B-frames (FFmpeg drops them with a warning if the driver can't).
# YOUTUBE_QUALITY is the QVBR quality target (lower = sharper/more bits).
YOUTUBE_QUALITY="${YOUTUBE_QUALITY:-22}"
YT_VAAPI_CODEC=""
choose_youtube_rate_control() {
    local max_k buf_k common
    max_k=$(to_kbps "$YOUTUBE_BITRATE"); [ "$max_k" -gt 0 ] 2>/dev/null || max_k=4500
    buf_k=$(( max_k * 2 ))
    common="-c:v h264_vaapi -profile:v high -compression_level 1 -bf 2 -g 60"
    if ffmpeg -hide_banner -v error -init_hw_device vaapi=va:$VAAPI_DEVICE -filter_hw_device va \
            -f lavfi -i testsrc2=s=1280x720:r=20 -t 1 -vf 'format=nv12,hwupload' \
            $common -rc_mode QVBR -global_quality "$YOUTUBE_QUALITY" -b:v ${max_k}k -maxrate ${max_k}k -bufsize ${buf_k}k \
            -f null - >/dev/null 2>&1; then
        YT_RC_QVBR=1
        YT_VAAPI_CODEC="$common -rc_mode QVBR -global_quality $YOUTUBE_QUALITY -b:v ${max_k}k -maxrate ${max_k}k -bufsize ${buf_k}k"
        log "[Encoder] h264_vaapi QVBR q=$YOUTUBE_QUALITY, cap ${max_k}k"
    else
        YT_VAAPI_CODEC="$common -rc_mode VBR -b:v $(( max_k * 83 / 100 ))k -maxrate ${max_k}k -bufsize ${buf_k}k"
        log "[Encoder] driver rejected QVBR - h264_vaapi VBR $(( max_k * 83 / 100 ))k, cap ${max_k}k"
    fi
}

# Same rate control for another bitrate cap (the 9:16 vertical encode)
YT_RC_QVBR=0
vaapi_codec_for() {
    local max_k=$1 buf_k=$(( $1 * 2 )) common="-c:v h264_vaapi -profile:v high -compression_level 1 -bf 2 -g 60"
    if [ "$YT_RC_QVBR" = "1" ]; then
        echo "$common -rc_mode QVBR -global_quality $YOUTUBE_QUALITY -b:v ${max_k}k -maxrate ${max_k}k -bufsize ${buf_k}k"
    else
        echo "$common -rc_mode VBR -b:v $(( max_k * 83 / 100 ))k -maxrate ${max_k}k -bufsize ${buf_k}k"
    fi
}

# Record the encoder actually in use (after VAAPI auto-fallback) for the WebUI
record_encoder_mode() {
    if [ "$HARDWARE_ACCEL" = "true" ]; then echo "vaapi" > "$WORKDIR/encoder_mode"; else echo "software" > "$WORKDIR/encoder_mode"; fi
}

update_weather_playlist() {
    if [ "$1" = "1" ] && [ -f "$WEATHER_COMBINED_FLASH" ]; then
        cat > "$WEATHER_LIST" <<EOF
file '$WEATHER_COMBINED'
duration $FLASH_ON_DURATION
file '$WEATHER_COMBINED_FLASH'
duration $FLASH_OFF_DURATION
file '$WEATHER_COMBINED'
duration $FLASH_ON_DURATION
file '$WEATHER_COMBINED_FLASH'
duration $FLASH_OFF_DURATION
file '$WEATHER_COMBINED'
duration $FLASH_ON_DURATION
file '$WEATHER_COMBINED_FLASH'
duration $FLASH_OFF_DURATION
file '$WEATHER_COMBINED'
duration $FLASH_ON_DURATION
file '$WEATHER_COMBINED_FLASH'
duration $FLASH_OFF_DURATION
file '$WEATHER_COMBINED'
EOF
    else
        echo -e "file '$WEATHER_COMBINED'\nduration 10\nfile '$WEATHER_COMBINED'" > "$WEATHER_LIST"
    fi
}

generate_music_playlist() {
    mkdir -p "$MUSIC_DIR"
    local music_files=()
    local seen_files=()
    shopt -s nullglob nocaseglob
    
    # Collect all MP3 files (lowercase and uppercase patterns)
    for f in "$MUSIC_DIR"/*.mp3 "$MUSIC_DIR"/*.MP3; do
        # Normalize path to detect duplicates (e.g., Song.mp3 vs Song.MP3)
        local normalized=$(printf '%s\n' "$f" | tr '[:upper:]' '[:lower:]')
        
        # Check if we've already seen this file (case-insensitive)
        local is_duplicate=0
        for seen in "${seen_files[@]}"; do
            if [ "$normalized" = "$seen" ]; then
                is_duplicate=1
                break
            fi
        done
        
        # Only add if not a duplicate and is a regular file
        if [ "$is_duplicate" -eq 0 ] && [ -f "$f" ]; then
            music_files+=("$f")
            seen_files+=("$normalized")
        fi
    done
    shopt -u nullglob nocaseglob

    if [ ${#music_files[@]} -eq 0 ]; then
        log "[Music] No MP3 files found in $MUSIC_DIR"
        return 1
    fi

    log "[Music] Found ${#music_files[@]} unique MP3 file(s) in playlist"
    > "$MUSIC_PLAYLIST"
    local esc
    for f in "${music_files[@]}"; do
        # Escape single quotes for the concat demuxer ("Don't Stop.mp3" etc.)
        esc=$(printf '%s' "$f" | sed "s/'/'\\\\''/g")
        echo "file '$esc'" >> "$MUSIC_PLAYLIST"
    done
    
    # Validate playlist has at least one entry
    if [ ! -s "$MUSIC_PLAYLIST" ]; then
        log "[Music] ERROR: Playlist file is empty!"
        return 1
    fi
    
    return 0
}

# ==============================================================================
#  INITIALIZATION
# ==============================================================================
log "--- 1. Checking Hardware Acceleration ---"
check_vaapi
record_encoder_mode
[ "$HARDWARE_ACCEL" = "true" ] && choose_youtube_rate_control

log "--- 2. Checking Weather Icons ---"
cat <<'EOF' > /tmp/download_icons.py
import os, requests
DESTINATION_FOLDER = "/config/weather_icons"
GITHUB_API_URL = "https://api.github.com/repos/basmilius/weather-icons/contents/production/fill/png/512"
def run():
    if not os.path.exists(DESTINATION_FOLDER): os.makedirs(DESTINATION_FOLDER)
    if len(os.listdir(DESTINATION_FOLDER)) > 5: return
    try:
        headers = {'User-Agent': 'VantageCamBoot'}
        resp = requests.get(GITHUB_API_URL, headers=headers, timeout=10)
        resp.raise_for_status()
        for item in [i for i in resp.json() if i['type']=='file' and i['name'].endswith('.png')]:
            with requests.get(item['download_url'], stream=True, timeout=(5, 30)) as r, open(os.path.join(DESTINATION_FOLDER, item['name']), 'wb') as f:
                for chunk in r.iter_content(chunk_size=8192): f.write(chunk)
    except Exception as e:
        print(f"[Icons] Download skipped/failed: {e}")
if __name__ == "__main__": run()
EOF
# Hard cap: a hung connection must never block the stream from starting
timeout 180 python3 /tmp/download_icons.py; rm /tmp/download_icons.py

mkdir -p "$ADS_BASE/topleft/DAY" "$ADS_BASE/topleft/NIGHT" "$ADS_BASE/topright/DAY" "$ADS_BASE/topright/NIGHT"

# ==============================================================================
#  OVERLAY LAYOUT (positions editable in the Admin WebUI)
# ==============================================================================
OVERLAY_LAYOUT_SH="$WORKDIR/overlay_layout.sh"
load_overlay_layout() {
    # Regenerates the shell fragment from overlay_layout.json (creating defaults
    # on first run), then sources it. The fragment holds only integer
    # assignments, so sourcing it is safe.
    python3 /overlay_layout.py sh > /dev/null 2>&1
    if [ -f "$OVERLAY_LAYOUT_SH" ]; then
        # shellcheck disable=SC1090
        . "$OVERLAY_LAYOUT_SH"
    fi
    # Fall back to the classic corner positions if anything went wrong
    : "${LAYOUT_TL_X:=20}"      "${LAYOUT_TL_Y:=20}"
    : "${LAYOUT_TL_W:=$SCALE_ADS_TL}"  "${LAYOUT_TL_H:=$SCALE_ADS_TL}"  "${LAYOUT_TL_ENABLED:=1}"
    : "${LAYOUT_TR_X:=$((2560 - SCALE_ADS_TR - 20))}" "${LAYOUT_TR_Y:=20}"
    : "${LAYOUT_TR_W:=$SCALE_ADS_TR}"  "${LAYOUT_TR_H:=$SCALE_ADS_TR}"  "${LAYOUT_TR_ENABLED:=1}"
    : "${LAYOUT_WEATHER_X:=1640}" "${LAYOUT_WEATHER_Y:=920}"
    : "${LAYOUT_WEATHER_W:=900}"  "${LAYOUT_WEATHER_H:=500}" "${LAYOUT_WEATHER_ENABLED:=1}"
    : "${LAYOUT_FACTS_X:=20}"     "${LAYOUT_FACTS_Y:=1000}"
    : "${LAYOUT_FACTS_W:=1100}"   "${LAYOUT_FACTS_H:=420}"  "${LAYOUT_FACTS_ENABLED:=0}"
}
layout_summary() {
    local tl_off tr_off wx_off fx_off
    [ "$LAYOUT_TL_ENABLED" = "1" ] || tl_off=" (off)"
    [ "$LAYOUT_TR_ENABLED" = "1" ] || tr_off=" (off)"
    [ "$LAYOUT_WEATHER_ENABLED" = "1" ] || wx_off=" (off)"
    [ "$LAYOUT_FACTS_ENABLED" = "1" ] || fx_off=" (off)"
    echo "TL ${LAYOUT_TL_W}x${LAYOUT_TL_H}@${LAYOUT_TL_X},${LAYOUT_TL_Y}${tl_off} | TR ${LAYOUT_TR_W}x${LAYOUT_TR_H}@${LAYOUT_TR_X},${LAYOUT_TR_Y}${tr_off} | Weather ${LAYOUT_WEATHER_W}x${LAYOUT_WEATHER_H}@${LAYOUT_WEATHER_X},${LAYOUT_WEATHER_Y}${wx_off} | Facts ${LAYOUT_FACTS_W}x${LAYOUT_FACTS_H}@${LAYOUT_FACTS_X},${LAYOUT_FACTS_Y}${fx_off}"
}
load_overlay_layout
log "Overlay layout: $(layout_summary)"

log "--- Configuring Stream Output ---"
build_output_target
if [ "$DIRECT_YOUTUBE_MODE" = "false" ]; then
    log "MediaMTX mode enabled"
    if [ "$ENABLE_LOCAL_STREAM" = "true" ] && [ "$ADMIN_PASS_IS_DEFAULT" = "true" ]; then
        log "WARNING: ADMIN_PASS is a shipped default - the exposed RTSP output is protected by well-known credentials. Change it!"
    fi
else
    log "Direct-to-YouTube mode enabled"
fi

# MediaMTX runs in both modes now: it is the credential-free camera relay
# (and, with ENABLE_LOCAL_STREAM, the RTSP output server). Its config was
# rendered by relays.py into $RUNTIME_DIR (chmod 600) and hot-reloads when a
# secret is replaced. Supervised: a crash must not leave the encoder blind.
(
    while true; do
        /usr/local/bin/mediamtx "$MEDIAMTX_CONF" 2>&1 | while IFS= read -r _l; do log "[MediaMTX] $_l"; done
        log "[MediaMTX] exited - restarting in 3s"
        sleep 3
    done
) &
log "Camera input: $CAMERA_INPUT_URL (relay: $CAMERA_RELAY, camera host $RTSP_HOST:$RTSP_PORT)"

# Output relay: injects the stream key(s) in memory. Always started so a key
# added later in the WebUI only needs an encoder restart.
(
    while true; do
        python3 -u /rtmp_relay.py 2>&1 | while IFS= read -r _l; do log "$_l"; done
        log "[Relay] exited - restarting in 2s"
        sleep 2
    done
) &
sleep 2

# Audio API always runs (the Docker healthcheck depends on its /health endpoint)
python3 /audio_api.py & sleep 1

# Admin WebUI (dashboard + on-demand stream preview) - see README
if [ "${ADMIN_WEBUI_ENABLED:-true}" = "true" ]; then
    log "--- Starting Admin WebUI on port ${ADMIN_PORT:-9999} ---"
    python3 /admin_api.py &
fi

if [ ! -f "$WEATHER_COMBINED" ]; then python3 /weather.py blank "$WEATHER_COMBINED" "900" "500"; fi
update_weather_playlist "0"
python3 /weather.py blank "$AD_FINAL_TL" "$SCALE_ADS_TL" "$SCALE_ADS_TL"
echo -e "file '$AD_FINAL_TL'\nduration 10\nfile '$AD_FINAL_TL'" > "$AD_PLAYLIST_TL"
python3 /weather.py blank "$AD_FINAL_TR" "$SCALE_ADS_TR" "$SCALE_ADS_TR"
echo -e "file '$AD_FINAL_TR'\nduration 10\nfile '$AD_FINAL_TR'" > "$AD_PLAYLIST_TR"
# Lake Facts card: transparent until the daemon below has something to show
python3 /lake_facts.py init >/dev/null 2>&1 || log "[Facts] could not create the blank card"

if [ "$FALLBACK_ENABLED" = "true" ]; then
    log "--- Generating Fallback Screen ---"
    # Scenes own the BRB artwork now: scenes.py renders the nominated fallback
    # scene to $FALLBACK_IMAGE so the operator can restyle it in the WebUI.
    # weather.py's generator stays as the safety net if that ever fails.
    if ! python3 /scenes.py init >/dev/null 2>&1 || [ ! -s "$FALLBACK_IMAGE" ]; then
        log "[Scenes] Scene render unavailable - using the built-in BRB card"
        python3 /weather.py fallback "$FALLBACK_IMAGE" "$YOUTUBE_WIDTH" "$YOUTUBE_HEIGHT" "We'll Be Right Back"
    fi
fi
# Always reset the mode at boot - a stale "fallback" left from a previous run
# would make the watchdog skip every recovery (it defers while in fallback).
echo "normal" > "$STREAM_MODE_FILE"

# ==============================================================================
#  BACKGROUND MANAGERS
# ==============================================================================
# DAY/NIGHT for sponsor rotation. In "sun" mode the answer is precomputed into
# $DAY_NIGHT_FILE by the solar manager below, so this stays a cheap file read
# even though it is called from tight loops; it falls back to the fixed clock
# schedule whenever that file is missing or stale.
get_mode() {
    if [ "$DAY_NIGHT_MODE" = "sun" ] && [ -s "$DAY_NIGHT_FILE" ]; then
        local m; m=$(cat "$DAY_NIGHT_FILE" 2>/dev/null)
        if [ "$m" = "DAY" ] || [ "$m" = "NIGHT" ]; then echo "$m"; return; fi
    fi
    local hr; hr=$(date +%-H)
    if [ "$hr" -ge "$DAY_START_HOUR" ] && [ "$hr" -lt "$DAY_END_HOUR" ]; then echo "DAY"; else echo "NIGHT"; fi
}

# Solar manager: resolves sunrise/sunset once a minute (the fetch itself is
# cached per day inside sun_times.py, so this is one HTTP call every 24h).
if [ "$DAY_NIGHT_MODE" = "sun" ]; then
    SUN_INIT=$(python3 /sun_times.py 2>/dev/null || echo "unavailable")
    log "Day/night source: sunrise-sunset (currently $SUN_INIT)"
    (
        LAST_SUN_MODE=""
        while true; do
            python3 /sun_times.py >/dev/null 2>&1
            NOW_MODE=$(cat "$DAY_NIGHT_FILE" 2>/dev/null)
            if [ -n "$NOW_MODE" ] && [ "$NOW_MODE" != "$LAST_SUN_MODE" ]; then
                [ -n "$LAST_SUN_MODE" ] && record_event "sponsor" "info" "Switched to $NOW_MODE sponsors (solar)"
                LAST_SUN_MODE="$NOW_MODE"
            fi
            sleep 60
        done
    ) &
else
    log "Day/night source: fixed clock (${DAY_START_HOUR}:00-${DAY_END_HOUR}:00)"
fi

# Sponsor rotation honours the schedule in /config/ads/sponsors.json. If that
# lookup fails for any reason we fall back to a plain directory glob, so a bug
# in the scheduler can never blank the overlays.
list_sponsors() {
    local slot="$1" mode="$2" out
    if out=$(python3 /sponsors.py list "$slot" "$mode" 2>/dev/null); then
        printf '%s\n' "$out"
        return
    fi
    shopt -s nocaseglob nullglob
    local d="$ADS_BASE/$slot/$mode"
    printf '%s\n' "$d"/*.png "$d"/*.jpg "$d"/*.jpeg "$d"/*.webp
}

# Airtime ledger (backgrounded - never delay a rotation for bookkeeping)
record_airtime() { python3 /sponsors.py record "$1" "$2" "$(basename "$3")" "$4" >/dev/null 2>&1 & }

# TL Manager
(
    shopt -s nocaseglob nullglob
    while true; do
        # Re-read the layout each pass so logos are re-rendered at the box size
        # the operator picked in the WebUI (keeps them crisp after a resize).
        [ -f "$OVERLAY_LAYOUT_SH" ] && . "$OVERLAY_LAYOUT_SH"
        TL_W="${LAYOUT_TL_W:-$SCALE_ADS_TL}"; TL_H="${LAYOUT_TL_H:-$SCALE_ADS_TL}"
        MODE=$(get_mode)
        mapfile -t FILES < <(list_sponsors topleft "$MODE" | grep -v '^[[:space:]]*$')
        if [ ${#FILES[@]} -eq 0 ]; then
            # Atomic swap: never rewrite the live overlay in place while ffmpeg reads it
            if python3 /weather.py blank "$AD_TEMP_TL" "$TL_W" "$TL_H"; then mv -f "$AD_TEMP_TL" "$AD_FINAL_TL"; fi
            LAST_AD_HASH_TL=""; sleep 60; else
            for f in "${FILES[@]}"; do
                if [ "$(get_mode)" != "$MODE" ]; then break; fi
                # Size is part of the cache key so a resize forces a re-render
                CURRENT_HASH=$(md5sum "$f" 2>/dev/null | cut -d' ' -f1)"-${TL_W}x${TL_H}"
                if [ "$CURRENT_HASH" != "$LAST_AD_HASH_TL" ] || [ ! -f "$AD_FINAL_TL" ]; then
                    if python3 /weather.py ad "$AD_TEMP_TL" "$f" "$TL_W" "$TL_H"; then mv -f "$AD_TEMP_TL" "$AD_FINAL_TL"; LAST_AD_HASH_TL="$CURRENT_HASH"; fi
                fi
                sleep "$AD_ROTATE_TIMER_TL"
                record_airtime topleft "$MODE" "$f" "$AD_ROTATE_TIMER_TL"
            done
        fi
    done
) &

# TR Manager
(
    shopt -s nocaseglob nullglob; TR_INDEX=0
    while true; do
        [ -f "$OVERLAY_LAYOUT_SH" ] && . "$OVERLAY_LAYOUT_SH"
        TR_W="${LAYOUT_TR_W:-$SCALE_ADS_TR}"; TR_H="${LAYOUT_TR_H:-$SCALE_ADS_TR}"
        MODE=$(get_mode)
        mapfile -t FILES < <(list_sponsors topright "$MODE" | grep -v '^[[:space:]]*$')
        if [ ${#FILES[@]} -eq 0 ]; then
            if python3 /weather.py blank "$AD_TEMP_TR" "$TR_W" "$TR_H"; then mv -f "$AD_TEMP_TR" "$AD_FINAL_TR"; fi
            LAST_AD_HASH_TR=""; sleep 60; else
            if [ $TR_INDEX -ge ${#FILES[@]} ]; then TR_INDEX=0; fi
            CURRENT_HASH=$(md5sum "${FILES[$TR_INDEX]}" 2>/dev/null | cut -d' ' -f1)"-${TR_W}x${TR_H}"
            if [ "$CURRENT_HASH" != "$LAST_AD_HASH_TR" ] || [ ! -f "$AD_FINAL_TR" ]; then
                if python3 /weather.py ad "$AD_TEMP_TR" "${FILES[$TR_INDEX]}" "$TR_W" "$TR_H"; then mv -f "$AD_TEMP_TR" "$AD_FINAL_TR"; LAST_AD_HASH_TR="$CURRENT_HASH"; fi
            fi
            sleep "$TR_SHOW_SECONDS"
            record_airtime topright "$MODE" "${FILES[$TR_INDEX]}" "$TR_SHOW_SECONDS"
            python3 /weather.py blank "$AD_TEMP_TR" "$TR_W" "$TR_H"; mv -f "$AD_TEMP_TR" "$AD_FINAL_TR"; LAST_AD_HASH_TR=""; sleep "$TR_HIDE_SECONDS"; TR_INDEX=$((TR_INDEX + 1))
        fi
    done
) &

# Weather Manager
if [ "$WEATHER_ENABLED" = "true" ]; then
    (
        sleep 5
        while true; do
            python3 /weather.py combined "$WEATHER_TEMP"
            if [ -f "$WEATHER_TEMP" ]; then
                mv -f "$WEATHER_TEMP" "$WEATHER_COMBINED"
                FLASH_TEMP="${WEATHER_TEMP%.png}_flash.png"
                if [ -f "$FLASH_TEMP" ]; then
                    mv -f "$FLASH_TEMP" "$WEATHER_COMBINED_FLASH"
                elif [ -f "$WEATHER_COMBINED_FLASH" ]; then
                    # Never delete the flash frame while a running encoder's
                    # playlist may still reference it (a missing concat entry
                    # kills ffmpeg). Overwrite it with the normal frame instead.
                    cp -f "$WEATHER_COMBINED" "${WEATHER_COMBINED_FLASH}.tmp" && mv -f "${WEATHER_COMBINED_FLASH}.tmp" "$WEATHER_COMBINED_FLASH"
                fi
                META_TEMP="${WEATHER_TEMP%.png}_meta.txt"
                if [ -f "$META_TEMP" ]; then update_weather_playlist "$(grep "needs_flash=" "$META_TEMP" | cut -d'=' -f2)"; mv -f "$META_TEMP" "$WEATHER_META"; fi
            fi
            if [ "$(grep "needs_flash=" "$WEATHER_META" 2>/dev/null | cut -d'=' -f2)" = "1" ]; then sleep 60; else sleep "$ALERTS_UPDATE_INTERVAL"; fi
        done
    ) &
fi

# Initialize audio mode only if missing - the user's persisted choice
# (e.g. music) survives container restarts.
if [ ! -f "/config/audio_mode" ]; then echo "muted" > "/config/audio_mode"; fi
if [ "$WATCHDOG_ENABLED" = "true" ] && [ "$HAS_YOUTUBE_KEY" = "true" ]; then log "--- Starting Self-Healing Watchdog ---"; python3 /watchdog.py & fi

# --- Weather-alert titles: names the alert in the YouTube title while it is in
# force (alert_titles.py). Reads the weather manager's alert check; never
# touches the encoder. Idle until enabled in the WebUI.
(
    while true; do
        python3 -u /alert_titles.py run 2>&1 | while IFS= read -r _l; do log "$_l"; done
        log "[Titles] alert title daemon exited - restarting in 30s"
        sleep 30
    done
) &

# --- Sunrise broadcast rollover: shortly before sunrise, hands a stream over to
# a fresh YouTube broadcast (broadcast_rollover.py). Only API calls: the
# encoder keeps running. Does nothing until switched on in the WebUI.
(
    while true; do
        python3 -u /broadcast_rollover.py run 2>&1 | while IFS= read -r _l; do log "$_l"; done
        log "[Rollover] broadcast rollover daemon exited - restarting in 30s"
        sleep 30
    done
) &

# --- Public snapshot: one still picture at an address with no login, on its
# own port (public_snapshot.py), for webcam maps. The port opens only when the
# feature is switched on in the WebUI.
(
    while true; do
        nice -n 10 python3 -u /public_snapshot.py run 2>&1 | while IFS= read -r _l; do log "$_l"; done
        log "[Snapshot] public snapshot daemon exited - restarting in 30s"
        sleep 30
    done
) &

# --- Lake Facts & Trivia: rotates the saved library onto the card and tops it
# up from Gemini (rarely - see lake_facts.py). Idle until enabled in the WebUI.
(
    while true; do
        python3 /lake_facts.py run 2>&1 | while IFS= read -r _l; do log "$_l"; done
        log "[Facts] overlay daemon exited - restarting in 15s"
        sleep 15
    done
) &

# --- Scene scheduler: takes cards to air at clock times or sunrise/sunset.
# Always supervised, but it does nothing at all until the operator enables it in
# the WebUI, so this costs one idle 30s loop on a default install.
(
    while true; do
        python3 /scene_schedule.py daemon 2>&1 | while IFS= read -r _l; do log "$_l"; done
        log "[Schedule] scheduler exited - restarting in 15s"
        sleep 15
    done
) &

# --- Home Assistant connector (optional): presence rules + events into HA.
# Supervised like the others; it can only ever read HA and swap the scene
# layer, so no failure here can take the stream down.
if [ -n "$HA_URL" ] && [ -n "$HA_TOKEN" ]; then
    log "--- Starting Home Assistant connector ($HA_URL) ---"
    (
        while true; do
            python3 /ha_bridge.py 2>&1 | while IFS= read -r _l; do log "$_l"; done
            log "[HA] connector exited - restarting in 15s"
            sleep 15
        done
    ) &
fi

# --- MQTT bridge (optional): Home Assistant / Node-RED control of the program bus
# Supervised: the bridge must never be able to take the stream down, and a
# broker that disappears must not leave the switch dead forever.
if [ -n "$MQTT_HOST" ]; then
    log "--- Starting MQTT bridge (broker $MQTT_HOST:${MQTT_PORT:-1883}) ---"
    (
        while true; do
            python3 /mqtt_bridge.py 2>&1 | while IFS= read -r _l; do log "$_l"; done
            log "[MQTT] bridge exited - restarting in 15s"
            sleep 15
        done
    ) &
fi

# --- Output bitrate monitor: logs what actually goes to YouTube every 30s and
# warns when it stays under 40% of the configured bitrate for 5 minutes on the
# camera (the BRB still image is expected to be low). Read-only: it never
# restarts anything.
if [ "$HAS_YOUTUBE_KEY" = "true" ]; then
    (
        target_k=$(to_kbps "$YOUTUBE_BITRATE"); [ "$target_k" -gt 0 ] 2>/dev/null || target_k=4500
        low_since=0; warned=0; prev_size=""
        while true; do
            sleep 30
            # The progress file's "bitrate=" is an average since the encoder
            # started; the change in total_size over the last 30s is what is
            # going out now.
            size=$(grep '^total_size=' "$FFMPEG_PROGRESS_FILE" 2>/dev/null | tail -n 1 | cut -d= -f2)
            case "$size" in ''|*[!0-9]*) prev_size=""; continue ;; esac
            if [ -z "$prev_size" ] || [ "$size" -lt "$prev_size" ]; then prev_size=$size; continue; fi
            br_k=$(( (size - prev_size) * 8 / 1000 / 30 )); prev_size=$size
            [ "$(cat "$STREAM_MODE_FILE" 2>/dev/null)" = "normal" ] || { low_since=0; warned=0; continue; }
            log "[Bitrate] output ${br_k} kbps (target ${target_k} kbps)"
            if [ "$br_k" -lt $(( target_k * 40 / 100 )) ]; then
                [ "$low_since" = "0" ] && low_since=$(date +%s)
                if [ "$warned" = "0" ] && [ $(( $(date +%s) - low_since )) -ge 300 ]; then
                    log "[Bitrate] WARNING: output under 40% of ${target_k} kbps for 5 minutes (now ${br_k} kbps)"
                    record_event "bitrate_low" "warn" "Output bitrate ${br_k} kbps, under 40% of ${target_k} kbps for 5 minutes"
                    warned=1
                fi
            else
                low_since=0; warned=0
            fi
        done
    ) &
fi

# ==============================================================================
#  MAIN STREAM ENCODING
# ==============================================================================
log "--- Starting Main Stream (Hardware: $HARDWARE_ACCEL, Direct YouTube: $DIRECT_YOUTUBE_MODE) ---"
record_event "boot" "info" "Container started (encoder: ${HARDWARE_ACCEL:+VAAPI}${HARDWARE_ACCEL:-software}, direct: $DIRECT_YOUTUBE_MODE)"

# Preflight: probe the ingest layer by layer (DNS -> TCP -> TLS) so a blocked
# port or a broken TLS path is named explicitly instead of surfacing as
# FFmpeg's generic "I/O error". Backgrounded so it never delays the stream.
if [ "$HAS_YOUTUBE_KEY" = "true" ]; then
    (
        python3 /ingest_probe.py --text "$YOUTUBE_URL" 2>/dev/null | while IFS= read -r _l; do log "$_l"; done
    ) &
fi

if [ "$SCALING_MODE" = "fill" ]; then
    CAMERA_FILTER="[0:v]scale=2560:1440:force_original_aspect_ratio=increase:flags=bicubic,crop=2560:1440,format=yuv420p[base]"
    CAMERA_FILTER_HW="[0:v]scale_vaapi=w=2560:h=1440:mode=hq:force_original_aspect_ratio=increase:force_divisible_by=2:format=nv12,hwdownload,format=nv12,crop=2560:1440,format=yuv420p[base]"
else
    CAMERA_FILTER="[0:v]scale=2560:1440:force_original_aspect_ratio=decrease:flags=bicubic,pad=2560:1440:(ow-iw)/2:(oh-ih)/2,format=yuv420p[base]"
    CAMERA_FILTER_HW="[0:v]scale_vaapi=w=2560:h=1440:mode=hq:force_original_aspect_ratio=decrease:force_divisible_by=2:format=nv12,hwdownload,format=nv12,pad=2560:1440:(ow-iw)/2:(oh-ih)/2,format=yuv420p[base]"
fi
# Three ways to build the camera picture, best first:
#   gpu   - decode, scale, letterbox AND overlay blending on VAAPI; frames stay
#           on the GPU from decode to h264_vaapi (CAMERA_FILTER_GPU + overlay_vaapi)
#   hwdec - decode + scale on VAAPI, overlays blended on the CPU (CAMERA_FILTER_HW)
#   cpu   - everything but the encode on the CPU (CAMERA_FILTER)
# The BRB image is never a VAAPI surface, so the fallback always uses CAMERA_FILTER.
HWDEC_INPUT_ARGS="-hwaccel vaapi -hwaccel_device va -hwaccel_output_format vaapi"
# GPU_OVERLAYS=false stops at "hwdec"; HW_DECODE=false goes straight to "cpu".
GPU_OVERLAYS="${GPU_OVERLAYS:-auto}"
COMPOSITE_MODE="cpu"
COMPOSITE_DECIDED=0
COMPOSITE_CEILING="gpu"
CAM_W=0; CAM_H=0
CAMERA_FILTER_GPU=""

# Camera size from the relay; the GPU letterbox needs it (no pad_vaapi in FFmpeg 6.1)
probe_camera_size() {
    local wh
    wh=$(timeout 15 ffprobe -v error -rtsp_transport tcp -timeout 5000000 -select_streams v:0 \
        -show_entries stream=width,height -of csv=p=0:s=x "$CAMERA_INPUT_URL" 2>/dev/null | head -n 1)
    case "$wh" in
        [0-9]*x[0-9]*) CAM_W=${wh%x*}; CAM_H=${wh#*x}; return 0 ;;
    esac
    return 1
}

# Builds CAMERA_FILTER_GPU for a CAM_W x CAM_H camera: [0:v] (VAAPI) -> [base]
# (VAAPI nv12, 2560x1440). Sizes are computed here rather than with
# force_original_aspect_ratio so the letterbox offsets are known exactly.
build_camera_filter_gpu() {
    local cw=2560 ch=1440 w h x y
    if [ "$SCALING_MODE" = "fill" ]; then
        # cover: the larger of the two scale factors
        if [ $(( CAM_W * ch )) -ge $(( CAM_H * cw )) ]; then
            h=$ch; w=$(( (CAM_W * ch / CAM_H) / 2 * 2 ))
        else
            w=$cw; h=$(( (CAM_H * cw / CAM_W) / 2 * 2 ))
        fi
        if [ "$w" = "$cw" ] && [ "$h" = "$ch" ]; then
            CAMERA_FILTER_GPU="[0:v]scale_vaapi=w=${cw}:h=${ch}:mode=hq:format=nv12[base]"
        else
            # No VAAPI crop in FFmpeg 6.1: the crop is a plain copy on the CPU
            # (no blending), then the frame goes back up for the overlays.
            CAMERA_FILTER_GPU="[0:v]scale_vaapi=w=${w}:h=${h}:mode=hq:format=nv12,hwdownload,format=nv12,crop=${cw}:${ch},hwupload[base]"
        fi
    else
        # fit: the smaller scale factor, centred, black bars from xstack_vaapi
        if [ $(( CAM_W * ch )) -ge $(( CAM_H * cw )) ]; then
            w=$cw; h=$(( (CAM_H * cw / CAM_W) / 2 * 2 ))
        else
            h=$ch; w=$(( (CAM_W * ch / CAM_H) / 2 * 2 ))
        fi
        if [ "$w" = "$cw" ] && [ "$h" = "$ch" ]; then
            CAMERA_FILTER_GPU="[0:v]scale_vaapi=w=${cw}:h=${ch}:mode=hq:format=nv12[base]"
        else
            x=$(( (cw - w) / 4 * 2 )); y=$(( (ch - h) / 4 * 2 ))
            # A 16x16 tile in the far corner sets the canvas to 2560x1440 and
            # fill=black paints the bars. The tile is cut from the camera itself
            # (shrunk, then blacked out by procamp) so both xstack inputs share
            # the camera's frame rate and timestamps. A separate constant source
            # had a different rate, which left the output frame rate unknown:
            # h264_vaapi then budgeted bits for a 90 kHz "frame rate" and the
            # stream fell to well under 1 Mbps.
            CAMERA_FILTER_GPU="[0:v]scale_vaapi=w=${w}:h=${h}:mode=hq:format=nv12,split=2[camsc][camt];[camt]scale_vaapi=w=16:h=16:format=nv12,procamp_vaapi=b=-100:c=0:s=0[corner];[camsc][corner]xstack_vaapi=inputs=2:layout=${x}_${y}|$((cw-16))_$((ch-16)):fill=black[base]"
        fi
    fi
}

# probe_graph URL EXTRA_INPUTS FILTERGRAPH: decode URL on VAAPI through
# FILTERGRAPH ([out] must be VAAPI frames) into h264_vaapi for 40 frames.
# Exercises the exact chain the broadcast will use. Logs why on failure.
probe_graph() {
    local probe_log="$RUNTIME_DIR/gpu_probe.log" rc=0
    timeout 30 ffmpeg -hide_banner -v info -nostdin -init_hw_device vaapi=va:$VAAPI_DEVICE -filter_hw_device va \
        $HWDEC_INPUT_ARGS $RTSP_INPUT_BASE -i "$1" $2 -an -frames:v 40 \
        -filter_complex "$3" -map "[out]" -c:v h264_vaapi -f null - >"$probe_log" 2>&1 || rc=1
    # The encoder must know the frame rate, or its rate control budgets bits
    # for the wrong rate (the output stream line then has no "NN fps").
    if [ "$rc" = "0" ] && ! sed -n '/^Output #0/,$p' "$probe_log" | grep -E "Stream #0:0.*Video: h264" | grep -qE "[0-9.]+ fps"; then
        log "[GPU]   encoder would not know the frame rate on this pipeline"
        rc=2
    fi
    [ "$rc" = "1" ] && grep -iE "error|fail|invalid|not support" "$probe_log" | tail -n 3 2>/dev/null | scrub_key | while IFS= read -r _l; do log "[GPU]   $_l"; done
    rm -f "$probe_log"
    return $rc
}
# Backwards-compatible single-input form (MediaMTX restreamer leg)
probe_hw_decode() { probe_graph "$1" "" "$2"; }

probe_mode() {
    case "$1" in
        gpu)
            [ "$CAM_W" -gt 0 ] 2>/dev/null || return 1
            build_camera_filter_gpu
            build_filter_chain gpu
            probe_graph "$CAMERA_INPUT_URL" "$OVERLAY_INPUTS" "${FILTER_CHAIN};[${LAST_V}]null[out]" ;;
        hwdec)
            probe_graph "$CAMERA_INPUT_URL" "" "${CAMERA_FILTER_HW};[base]format=nv12,hwupload[out]" ;;
        *) return 0 ;;
    esac
}

mode_allowed() {
    case "$1" in
        gpu)   [ "$GPU_OVERLAYS" != "false" ] && [ "$COMPOSITE_CEILING" = "gpu" ] ;;
        hwdec) [ "$COMPOSITE_CEILING" != "cpu" ] ;;
        *)     return 0 ;;
    esac
}

# Picks COMPOSITE_MODE once per container (COMPOSITE_DECIDED=1 after a real
# probe against the camera). If the GPU cannot do a stage - codec it cannot
# decode, overlay_vaapi/xstack_vaapi missing - the probe fails here and the
# broadcast starts on the next mode down instead of failing on air.
decide_composite() {
    # GPU decoder keeps failing: CPU decode until the hold runs out (the
    # encode stays on VAAPI), then the probes below run again.
    if gpu_decode_on_hold; then COMPOSITE_MODE="cpu"; return 0; fi
    if [ "$GPU_DECODE_HOLD_UNTIL" -gt 0 ]; then
        GPU_DECODE_HOLD_UNTIL=0; COMPOSITE_DECIDED=0
        log "[GPU] Trying the GPU decoder again"
    fi
    [ "$COMPOSITE_DECIDED" = "1" ] && return 0
    if [ "$HARDWARE_ACCEL" != "true" ] || [ "$HW_DECODE" = "false" ]; then
        COMPOSITE_MODE="cpu"; COMPOSITE_DECIDED=1; return 0
    fi
    # Camera not up yet: start on GPU decode optimistically (needs no camera
    # size); the startup failure path drops further if it does not work out.
    if ! camera_relay_ready; then
        if mode_allowed hwdec; then COMPOSITE_MODE="hwdec"; else COMPOSITE_MODE="cpu"; fi
        return 0
    fi
    probe_camera_size || log "[GPU] Could not read the camera resolution - GPU overlays skipped this time"
    local m
    for m in gpu hwdec; do
        mode_allowed "$m" || continue
        if probe_mode "$m"; then
            COMPOSITE_MODE="$m"; COMPOSITE_DECIDED=1
            log "[GPU] $(describe_composite) (camera ${CAM_W}x${CAM_H})"
            return 0
        fi
        log "[GPU] '$m' pipeline failed its probe - trying the next one down"
    done
    COMPOSITE_MODE="cpu"; COMPOSITE_DECIDED=1
    log "[GPU] VAAPI could not decode the camera - decoding on the CPU instead (encode stays on VAAPI)"
}

describe_composite() {
    case "$COMPOSITE_MODE" in
        gpu)   echo "Camera decode + scale + overlays on VAAPI (GPU)" ;;
        hwdec) echo "Camera decode + scale on VAAPI (GPU), overlays on the CPU" ;;
        *)     echo "Camera decode on the CPU" ;;
    esac
}

# The encoder would not start while the camera is up. Re-probe the current
# mode so an unrelated failure (rejected stream key, bad overlay) never costs
# the GPU path; only a failing probe steps down one mode, for the rest of
# this container's life. Returns 0 when it stepped down.
composite_step_down() {
    [ "$COMPOSITE_MODE" = "cpu" ] && return 1
    camera_ready || return 1
    probe_camera_size || true
    probe_mode "$COMPOSITE_MODE" && return 1
    local from="$COMPOSITE_MODE"
    if [ "$from" = "gpu" ]; then COMPOSITE_CEILING="hwdec"; else COMPOSITE_CEILING="cpu"; fi
    COMPOSITE_DECIDED=0
    decide_composite
    log "[GPU] Encoder would not start on the '$from' pipeline - now: $(describe_composite)"
    record_event "gpu_step_down" "warn" "VAAPI '$from' pipeline failed - now: $(describe_composite)"
    return 0
}

# Sets FILTER_CHAIN/OVERLAY_INPUTS for the current mode and CAM_INPUT_ARGS
# (the camera input incl. hwaccel flags). Called before every camera launch.
prepare_camera_graph() {
    CAM_INPUT_ARGS="$RTSP_INPUT_OPTS"
    case "$COMPOSITE_MODE" in
        gpu)
            build_camera_filter_gpu
            build_filter_chain gpu
            CAM_INPUT_ARGS="$HWDEC_INPUT_ARGS $RTSP_INPUT_OPTS" ;;
        hwdec)
            build_filter_chain hw
            CAM_INPUT_ARGS="$HWDEC_INPUT_ARGS $RTSP_INPUT_OPTS" ;;
        *)  build_filter_chain ;;
    esac
}

# ==============================================================================
#  INPUTS CONFIGURATION (FIX: Split RTSP and Overlays)
# ==============================================================================
# We split the inputs so we can re-use the overlays on the BRB screen.
# RTSP Input Options - Optimized for reliability over low latency
# - rtsp_transport tcp: Retransmits lost packets (unlike UDP)
# - buffer_size: 4MB receive buffer for network hiccups
# - max_delay: Allow up to 500ms delay to reassemble packets
# - fflags: Generate timestamps, discard corrupt frames cleanly
# - err_detect: Ignore decode errors instead of failing
# - thread_queue_size: Large queue for bursty network conditions
# - timeout: 3 second timeout for initial connect and for reads (detect failures faster)
# - input: the loopback camera relay (CAMERA_INPUT_URL), never the camera URL
RTSP_INPUT_BASE="-thread_queue_size 2048 -rtsp_transport tcp -buffer_size 4194304 -max_delay 500000 -fflags +genpts+discardcorrupt -err_detect ignore_err -timeout 3000000"
RTSP_INPUT_OPTS="$RTSP_INPUT_BASE -i $CAMERA_INPUT_URL"
# Overlay positions come from /config/overlay_layout.json (editable in the
# Admin WebUI). Coordinates are absolute within the 2560x1440 canvas above.
add_overlay() {
    local path=$1; local x=$2; local y=$3; local w=$4; local h=$5

    # Append to OVERLAY_INPUTS instead of the main string, so we can reuse it
    OVERLAY_INPUTS="$OVERLAY_INPUTS -f concat -safe 0 -stream_loop -1 -i $path"

    # force_original_aspect_ratio=decrease: resizing a box never distorts a logo
    local scale_cmd="scale=${w}:${h}:force_original_aspect_ratio=decrease"
    if [ "$GRAPH_KIND" = "gpu" ]; then
        # Blend on the GPU. The playlists only emit a frame when the image
        # changes (1-10s per entry), so the scale + upload below runs a few
        # times a second at most; overlay_vaapi repeats the last overlay frame
        # for every camera frame. VAAPI blends premultiplied alpha, PNGs are
        # straight alpha, hence premultiply before the upload.
        FILTER_CHAIN="${FILTER_CHAIN};[${INPUT_COUNT}:v]${scale_cmd},format=rgba,premultiply=inplace=1,format=bgra,hwupload[ovr${INPUT_COUNT}];[${LAST_V}][ovr${INPUT_COUNT}]overlay_vaapi=x=${x}:y=${y}:eof_action=pass:shortest=0[v${INPUT_COUNT}]"
    else
        FILTER_CHAIN="${FILTER_CHAIN};[${INPUT_COUNT}:v]${scale_cmd},format=rgba[ovr${INPUT_COUNT}];[${LAST_V}][ovr${INPUT_COUNT}]overlay=${x}:${y}:eof_action=pass:shortest=0[v${INPUT_COUNT}]"
    fi
    LAST_V="v$INPUT_COUNT"; INPUT_COUNT=$((INPUT_COUNT+1))
}

# Builds OVERLAY_INPUTS + FILTER_CHAIN from the layout currently ON DISK.
# FFmpeg fixes its filter graph at launch, so this has to run before EVERY
# launch rather than once at boot: "Save & Apply" in the WebUI restarts the
# encoder precisely so it picks the new positions up, and a graph built at
# boot would silently re-apply the old ones (encoder restarted, overlay
# unchanged on air). The same applies to watchdog/freeze restarts and to the
# BRB screen, which shares these overlays.
# Argument: "gpu" (VAAPI camera + overlay_vaapi, call build_camera_filter_gpu
# first), "hw" (VAAPI camera, CPU overlays) or nothing (all CPU, also the BRB).
build_filter_chain() {
    load_overlay_layout
    OVERLAY_INPUTS=""
    GRAPH_KIND="${1:-cpu}"
    case "$GRAPH_KIND" in
        gpu) FILTER_CHAIN="$CAMERA_FILTER_GPU" ;;
        hw)  FILTER_CHAIN="$CAMERA_FILTER_HW" ;;
        *)   FILTER_CHAIN="$CAMERA_FILTER" ;;
    esac
    LAST_V="base"
    INPUT_COUNT=1
    # Scene layer FIRST: a full-frame 2560x1440 image whose file is swapped
    # atomically to take an away card to air. Transparent while the camera is
    # live, so it costs a blend and nothing else. Being first means sponsors and
    # the weather block still draw on top of an away card.
    python3 /scenes.py init >/dev/null 2>&1 || true
    if [ -s "$SCENE_LAYER_LIST" ]; then
        add_overlay "$SCENE_LAYER_LIST" 0 0 2560 1440
    else
        log "[Scenes] scene layer unavailable - on-air switching disabled this run"
    fi
    if [ "$LAYOUT_TL_ENABLED" = "1" ]; then
        add_overlay "$AD_PLAYLIST_TL" "$LAYOUT_TL_X" "$LAYOUT_TL_Y" "$LAYOUT_TL_W" "$LAYOUT_TL_H"
    fi
    if [ "$LAYOUT_TR_ENABLED" = "1" ]; then
        add_overlay "$AD_PLAYLIST_TR" "$LAYOUT_TR_X" "$LAYOUT_TR_Y" "$LAYOUT_TR_W" "$LAYOUT_TR_H"
    fi
    if [ "$WEATHER_ENABLED" = "true" ] && [ "$LAYOUT_WEATHER_ENABLED" = "1" ]; then
        add_overlay "$WEATHER_LIST" "$LAYOUT_WEATHER_X" "$LAYOUT_WEATHER_Y" "$LAYOUT_WEATHER_W" "$LAYOUT_WEATHER_H"
    fi
    if [ "$LAYOUT_FACTS_ENABLED" = "1" ] && [ -s "$FACTS_LIST" ]; then
        add_overlay "$FACTS_LIST" "$LAYOUT_FACTS_X" "$LAYOUT_FACTS_Y" "$LAYOUT_FACTS_W" "$LAYOUT_FACTS_H"
    fi
}
build_filter_chain

# A keyframe every KEYFRAME_SECONDS regardless of camera frame rate (YouTube
# wants 2s). Empty when disabled with KEYFRAME_SECONDS=0. Kept as an array:
# the expression contains '*' and must never go through pathname expansion.
KEYFRAME_ARGS=()
case "$KEYFRAME_SECONDS" in
    (""|0|*[!0-9]*) ;;
    (*) KEYFRAME_ARGS=(-force_key_frames "expr:gte(t,n_forced*${KEYFRAME_SECONDS})") ;;
esac


# ==============================================================================
#  VERTICAL 9:16 STREAM  (settings: vertical_stream.py / WebUI Broadcast page)
# ==============================================================================
# When on, the composited 2560x1440 picture is split in two: the 16:9 branch
# is exactly what it was, the second branch is the centre 9:16 crop (the
# layout editor's mobile crop guide), scaled and encoded with the same
# encoder strategy. That encode is a second FFmpeg output to a loopback-only
# MediaMTX path; the forwarder further down copies it to the vertical ingest
# (through the key-injecting RTMP relay) with its own retry and backoff, so a
# dead vertical ingest never takes the 16:9 stream down.
VERTICAL_ACTIVE=0           # the next/current launch carries the 9:16 output
VERTICAL_SKIP=0             # leave it out of the next launch attempt
VERTICAL_HW_CROP=""         # 1 when crop works on VAAPI frames (probed once)
VERTICAL_PROVEN_SIG=""      # settings the camera encoder has started with
VERTICAL_SUSPEND_FILE="$RUNTIME_DIR/vertical_suspended"
rm -f "$VERTICAL_SUSPEND_FILE"

load_vertical_facts() {
    VERTICAL_ENABLED=false; VERTICAL_HAS_KEY=false; VERTICAL_SIG=""
    local f
    f=$(python3 /vertical_stream.py shell 2>/dev/null) && eval "$f"
}
vertical_status() { python3 /vertical_stream.py status "$@" >/dev/null 2>&1; }

# Can the GPU pipeline crop without leaving the GPU? FFmpeg 6.1's crop filter
# refuses VAAPI frames; newer ones crop them and scale_vaapi honours it.
# Checked for real: a red picture with a blue centre column must come out
# with a blue left edge. Otherwise the GPU path crops a downloaded copy.
probe_vertical_hw_crop() {
    [ -n "$VERTICAL_HW_CROP" ] && return 0
    VERTICAL_HW_CROP=0
    local px
    px=$(timeout 20 ffmpeg -hide_banner -v error -nostdin -init_hw_device vaapi=va:$VAAPI_DEVICE -filter_hw_device va \
        -f lavfi -i "color=red:s=2560x1440:d=1,drawbox=x=875:y=0:w=810:h=1440:color=blue:t=fill" -frames:v 1 \
        -vf "format=nv12,hwupload,${VERTICAL_CROP},scale_vaapi=w=270:h=480:format=nv12,hwdownload,format=nv12,crop=8:8:0:236,scale=1:1,format=rgb24" \
        -f rawvideo - 2>/dev/null | od -An -tu1 | tr -s ' ')
    set -- $px
    if [ "$#" -ge 3 ] && [ "$3" -gt 150 ] && [ "$1" -lt 100 ]; then
        VERTICAL_HW_CROP=1
        log "[Vertical] 9:16 crop runs on the GPU"
    else
        log "[Vertical] 9:16 crop: this FFmpeg cannot crop on the GPU - cropping a downloaded copy on the CPU"
    fi
}

# Decides, in the supervisor's own shell, whether the next launch carries the
# 9:16 output (the launch itself runs in a subshell and inherits the result).
vertical_decide() {
    VERTICAL_ACTIVE=0
    [ "$DIRECT_YOUTUBE_MODE" = "true" ] || return 0
    load_vertical_facts
    [ "$VERTICAL_ENABLED" = "true" ] && [ "$VERTICAL_HAS_KEY" = "true" ] || return 0
    [ "$VERTICAL_SKIP" = "1" ] && return 0
    [ "$(cat "$VERTICAL_SUSPEND_FILE" 2>/dev/null)" = "$VERTICAL_SIG" ] && return 0
    VERTICAL_ACTIVE=1
    if [ "$HARDWARE_ACCEL" = "true" ] && [ "$COMPOSITE_MODE" = "gpu" ]; then probe_vertical_hw_crop; fi
}

# Filter tail from the composited picture [$1] to [vvert] for graph kind $2.
# Every tail ends in setsar=1: on the GPU crop path scale_vaapi derives the
# output pixel aspect from the UNcropped 2560x1440 surface, which flagged the
# 9:16 frame as 16:9 (SAR 3.16) and players squashed it into a 16:9 box.
#   gpu - VAAPI surfaces end to end, hw - CPU frames + VAAPI encode, cpu - software
vertical_tail() {
    local src=$1 scale_hw="scale_vaapi=w=${VERTICAL_W}:h=${VERTICAL_H}:mode=hq:format=nv12"
    case "$2" in
        gpu)
            if [ "$VERTICAL_HW_CROP" = "1" ]; then
                echo "[$src]${VERTICAL_CROP},${scale_hw},setsar=1[vvert]"
            else
                echo "[$src]hwdownload,format=nv12,${VERTICAL_CROP},hwupload,${scale_hw},setsar=1[vvert]"
            fi ;;
        hw)  echo "[$src]${VERTICAL_CROP},format=nv12,hwupload,${scale_hw},setsar=1[vvert]" ;;
        *)   echo "[$src]${VERTICAL_CROP},scale=${VERTICAL_W}:${VERTICAL_H}:flags=bicubic,format=yuv420p,setsar=1[vvert]" ;;
    esac
}

# "<chain>;[LAST]<16:9 tail>" -> the same graph with split=2 and the 9:16 branch.
# The 16:9 tail is reused unchanged. No-op unless VERTICAL_ACTIVE.
with_vertical_branch() {
    local graph="$1" kind="$2"
    if [ "$VERTICAL_ACTIVE" != "1" ]; then echo "$graph"; return; fi
    local tail="${graph#"${FILTER_CHAIN};[${LAST_V}]"}"
    echo "${FILTER_CHAIN};[${LAST_V}]split=2[vmain][vside];[vmain]${tail};$(vertical_tail vside "$kind")"
}

# The second output (array VERT_OUT): 9:16 video + the same audio source ($1),
# to the loopback MediaMTX path. Empty unless VERTICAL_ACTIVE.
vertical_output_args() {
    VERT_OUT=()
    [ "$VERTICAL_ACTIVE" = "1" ] || return 0
    local codec
    if [ "$HARDWARE_ACCEL" = "true" ]; then
        codec=$(vaapi_codec_for "$VERTICAL_BITRATE_K")
    else
        codec="-c:v libx264 -preset $SOFTWARE_PRESET -crf $SOFTWARE_CRF -b:v ${VERTICAL_BITRATE_K}k -maxrate ${VERTICAL_BITRATE_K}k -bufsize $(( VERTICAL_BITRATE_K * 2 ))k -g 60"
    fi
    # shellcheck disable=SC2206
    VERT_OUT=(-map "[vvert]" -map "$1" $codec "${KEYFRAME_ARGS[@]}" -c:a aac -b:a 128k -ac 2 \
              -f rtsp -rtsp_transport tcp "$VERTICAL_LOCAL_URL")
}

# --- Vertical forwarder: copies the encoder's 9:16 output from the loopback
# MediaMTX path to the vertical ingest (relay adds the key). No re-encode.
# It has its own retry/backoff and is the only thing a dead vertical ingest
# can take down. Writes vertical_status.json for the WebUI's live indicator.
if [ "$DIRECT_YOUTUBE_MODE" = "true" ]; then
    (
        fails=0; last_state=""; last_note=""; reconnect_pause=""
        set_state() {
            # write on a change, and every call while streaming (heartbeat)
            if [ "$1" != "$last_state" ] || [ "${2:-}" != "$last_note" ] || [ "$1" = "streaming" ]; then
                vertical_status "$@"
                last_note="${2:-}"
            fi
            if [ "$1" != "$last_state" ]; then
                case "$1" in
                    streaming) log "[Vertical] forwarding the 9:16 stream to its ingest" ;;
                    no_key)    log "[Vertical] enabled but no vertical stream key is set" ;;
                    suspended) ;;
                    off)       [ -n "$last_state" ] && log "[Vertical] off" ;;
                esac
                last_state=$1
            fi
        }
        while true; do
            load_vertical_facts
            if [ "$VERTICAL_ENABLED" != "true" ]; then set_state off; fails=0; sleep 10; continue; fi
            if [ "$VERTICAL_HAS_KEY" != "true" ]; then set_state no_key "Add the vertical stream key"; sleep 10; continue; fi
            if [ "$(cat "$VERTICAL_SUSPEND_FILE" 2>/dev/null)" = "$VERTICAL_SIG" ]; then
                set_state suspended "The encoder would not start with the 9:16 output. Save & Apply to try again."
                sleep 10; continue
            fi
            if is_paused; then set_state waiting "Broadcast stopped"; sleep 5; continue; fi
            if ! rtsp_path_ready "${VERTICAL_LOCAL_URL##*/}"; then
                set_state waiting "Waiting for the encoder's 9:16 output"
                sleep 3; continue
            fi
            # Current relay listener for the vertical destination
            load_stream_facts >/dev/null 2>&1
            if [ -z "$RELAY_VERTICAL_URL" ]; then
                set_state retrying "The vertical URL is not a valid rtmp:// or rtmps:// address"
                sleep 15; continue
            fi
            rm -f "$RUNTIME_DIR/vertical_reconnect"
            set_state connecting "Connecting to the vertical ingest"
            started=$(date +%s)
            : > "$RUNTIME_DIR/vertical_ffmpeg.log"
            ffmpeg -hide_banner -loglevel warning -nostdin -rtsp_transport tcp -i "$VERTICAL_LOCAL_URL" \
                -map 0 -c copy -f flv "$RELAY_VERTICAL_URL" \
                </dev/null >/dev/null 2> >(scrub_key | tee -a "$RUNTIME_DIR/vertical_ffmpeg.log" | while IFS= read -r _l; do log "[Vertical] $_l"; done) &
            pid=$!
            beat=0
            while kill -0 "$pid" 2>/dev/null; do
                sleep 5; beat=$((beat + 5))
                # streaming once it has stayed up 10s; refresh the report every 30s
                if [ "$beat" -ge 10 ] && { [ "$last_state" != "streaming" ] || [ $((beat % 30)) -eq 0 ]; }; then
                    set_state streaming ""
                    fails=0
                fi
                load_vertical_facts
                if [ "$VERTICAL_ENABLED" != "true" ]; then kill "$pid" 2>/dev/null; fi
                # Key replaced in the WebUI: reconnect so the relay uses it
                if [ -f "$RUNTIME_DIR/vertical_reconnect" ]; then
                    # "pause=N": stay away N seconds so YouTube sees the key
                    # go and come back (it starts a waiting broadcast then)
                    reconnect_pause=$(sed -n 's/^pause=\([0-9]\{1,2\}\)$/\1/p' "$RUNTIME_DIR/vertical_reconnect" 2>/dev/null | head -n 1)
                    rm -f "$RUNTIME_DIR/vertical_reconnect"
                    if [ -n "$reconnect_pause" ]; then
                        log "[Vertical] reconnecting on request, after a ${reconnect_pause}s pause"
                    else
                        log "[Vertical] stream key replaced - reconnecting"
                    fi
                    kill "$pid" 2>/dev/null; fails=0
                fi
            done
            wait "$pid" 2>/dev/null
            if [ -n "$reconnect_pause" ]; then
                set_state connecting "Reconnecting to the vertical ingest"
                sleep "$reconnect_pause"
                reconnect_pause=""; fails=0
                continue
            fi
            ran=$(( $(date +%s) - started ))
            fails=$((fails + 1))
            backoff=$(( fails * 5 )); [ "$backoff" -gt 60 ] && backoff=60
            why=$(grep -v '^\s*$' "$RUNTIME_DIR/vertical_ffmpeg.log" 2>/dev/null | tail -n 1 | cut -c1-200)
            # A restart of the main encoder ends the input too: that is not
            # a vertical failure, just wait for the output to come back.
            if ! rtsp_path_ready "${VERTICAL_LOCAL_URL##*/}"; then
                fails=0
                set_state waiting "Waiting for the encoder's 9:16 output"
                sleep 2; continue
            fi
            log "[Vertical] forwarder stopped after ${ran}s${why:+ ($why)} - retrying in ${backoff}s"
            [ "$fails" = "3" ] && record_event "vertical_fail" "warn" "Vertical 9:16 stream keeps disconnecting${why:+: $why} (16:9 unaffected)"
            set_state retrying "Disconnected${why:+: $why} - retry in ${backoff}s"
            sleep "$backoff"
        done
    ) &
else
    load_vertical_facts
    [ "$VERTICAL_ENABLED" = "true" ] && log "[Vertical] the 9:16 stream needs direct-to-YouTube mode (ENABLE_LOCAL_STREAM=false) - not started"
    [ "$VERTICAL_ENABLED" = "true" ] && vertical_status unsupported "Needs direct-to-YouTube mode (ENABLE_LOCAL_STREAM=false)"
fi

# Did the last failed start die on the 9:16 output (output file #1)?
vertical_broke_start() {
    [ "$VERTICAL_ACTIVE" = "1" ] || return 1
    tail -n 20 "$FFMPEG_LOG" 2>/dev/null | grep -qE "output file #1|output stream 1:|/${VERTICAL_LOCAL_URL##*/}"
}

if [ "$DIRECT_YOUTUBE_MODE" = "true" ]; then
    log "--- Direct YouTube Mode: Single FFmpeg pipeline ---"

    run_camera_ffmpeg() {
        local audio_mode="$1"
        refresh_stream_facts >&2
        prepare_camera_graph
        local cam_input="$CAM_INPUT_ARGS"
        log "Overlay layout: $(layout_summary)" >&2
        log "On air: $(cat "$PROGRAM_FILE" 2>/dev/null || echo live)" >&2
        log "Pipeline: $(describe_composite)" >&2
        if [ "$COMPOSITE_MODE" = "gpu" ]; then
            # Already a VAAPI surface: no download/upload anywhere
            local final_filters="${FILTER_CHAIN};[${LAST_V}]scale_vaapi=w=${YOUTUBE_WIDTH}:h=${YOUTUBE_HEIGHT}:mode=hq:format=nv12[vfinal]"
            local hw_init="-init_hw_device vaapi=va:$VAAPI_DEVICE -filter_hw_device va"
            local video_codec="$YT_VAAPI_CODEC"
        elif [ "$HARDWARE_ACCEL" = "true" ]; then
            local final_filters="${FILTER_CHAIN};[${LAST_V}]format=nv12,hwupload,scale_vaapi=w=${YOUTUBE_WIDTH}:h=${YOUTUBE_HEIGHT}:mode=hq[vfinal]"
            local hw_init="-init_hw_device vaapi=va:$VAAPI_DEVICE -filter_hw_device va"
            local video_codec="$YT_VAAPI_CODEC"
        else
            local final_filters="${FILTER_CHAIN};[${LAST_V}]scale=${YOUTUBE_WIDTH}:${YOUTUBE_HEIGHT},format=yuv420p[vfinal]"
            local hw_init=""
            local video_codec="-c:v libx264 -preset $SOFTWARE_PRESET -crf $SOFTWARE_CRF -b:v $YOUTUBE_BITRATE -maxrate $YOUTUBE_BITRATE -bufsize 9000k -g 60"
        fi
        local vkind=cpu
        if [ "$COMPOSITE_MODE" = "gpu" ]; then vkind=gpu; elif [ "$HARDWARE_ACCEL" = "true" ]; then vkind=hw; fi
        final_filters=$(with_vertical_branch "$final_filters" "$vkind")
        [ "$VERTICAL_ACTIVE" = "1" ] && log "[Vertical] 9:16 output on (${VERTICAL_W}x${VERTICAL_H}, ${VERTICAL_BITRATE_K}k)" >&2

        # Combine RTSP Input + Overlay Inputs
        # NOTE: stdout stays redirected to stderr so $(...) PID capture stays clean;
        # stderr is tee'd into $FFMPEG_LOG for the Admin WebUI log viewer.
        # The 9:16 output (VERT_OUT, empty when off) follows the 16:9 one, so
        # the 16:9 output stays output #0 with its options unchanged.
        if [ "$audio_mode" = "unmuted" ]; then
            vertical_output_args "0:a?"
            ffmpeg -hide_banner -loglevel warning $hw_init $cam_input $OVERLAY_INPUTS -filter_complex "$final_filters" -map "[vfinal]" -map 0:a? $video_codec "${KEYFRAME_ARGS[@]}" -c:a aac -b:a 128k -ac 2 $FFMPEG_PROGRESS_ARG $OUTPUT_EXTRA -f "$OUTPUT_FORMAT" "$OUTPUT_TARGET" "${VERT_OUT[@]}" 1>&2 2> >(scrub_key | decode_guard "$HWDEC_STATE_MAIN" | tee -a "$FFMPEG_LOG" >&2) &
        elif [ "$audio_mode" = "music" ]; then
            # Music mode: stream from playlist, loop infinitely with -stream_loop -1
            vertical_output_args "$((INPUT_COUNT)):a"
            ffmpeg -hide_banner -loglevel warning $hw_init $cam_input $OVERLAY_INPUTS -stream_loop -1 -f concat -safe 0 -i "$MUSIC_PLAYLIST" -filter_complex "$final_filters" -map "[vfinal]" -map $((INPUT_COUNT)):a $video_codec "${KEYFRAME_ARGS[@]}" -c:a aac -b:a 128k -ac 2 $FFMPEG_PROGRESS_ARG $OUTPUT_EXTRA -f "$OUTPUT_FORMAT" "$OUTPUT_TARGET" "${VERT_OUT[@]}" 1>&2 2> >(scrub_key | decode_guard "$HWDEC_STATE_MAIN" | tee -a "$FFMPEG_LOG" >&2) &
        else
            vertical_output_args "$((INPUT_COUNT)):a"
            ffmpeg -hide_banner -loglevel warning $hw_init $cam_input $OVERLAY_INPUTS -f lavfi -i anullsrc=channel_layout=stereo:sample_rate=44100 -filter_complex "$final_filters" -map "[vfinal]" -map $((INPUT_COUNT)):a $video_codec "${KEYFRAME_ARGS[@]}" -c:a aac -b:a 128k $FFMPEG_PROGRESS_ARG $OUTPUT_EXTRA -f "$OUTPUT_FORMAT" "$OUTPUT_TARGET" "${VERT_OUT[@]}" 1>&2 2> >(scrub_key | decode_guard "$HWDEC_STATE_MAIN" | tee -a "$FFMPEG_LOG" >&2) &
        fi
        echo $!
    }

    run_fallback_ffmpeg() {
        log "[Fallback] Starting 'We'll Be Right Back' stream (With Overlays)..." >&2
        refresh_stream_facts >&2
        build_filter_chain
        log "Overlay layout: $(layout_summary)" >&2

        # Fresh progress file so the Docker healthcheck stays green during
        # camera outages (the BRB encoder keeps it advancing)
        rm -f "$FFMPEG_PROGRESS_FILE"; touch "$FFMPEG_PROGRESS_FILE"

        # BRB Input acts as Input 0
        local BRB_INPUT_OPTS="-loop 1 -re -i $FALLBACK_IMAGE"

        if [ "$HARDWARE_ACCEL" = "true" ]; then
            local final_filters="${FILTER_CHAIN};[${LAST_V}]format=nv12,hwupload,scale_vaapi=w=${YOUTUBE_WIDTH}:h=${YOUTUBE_HEIGHT}:mode=hq[vfinal]"
            local hw_init="-init_hw_device vaapi=va:$VAAPI_DEVICE -filter_hw_device va"
            local video_codec="$YT_VAAPI_CODEC"
        else
            local final_filters="${FILTER_CHAIN};[${LAST_V}]scale=${YOUTUBE_WIDTH}:${YOUTUBE_HEIGHT},format=yuv420p[vfinal]"
            local hw_init=""
            local video_codec="-c:v libx264 -preset $SOFTWARE_PRESET -tune stillimage -b:v $YOUTUBE_BITRATE -maxrate $YOUTUBE_BITRATE -bufsize 9000k -g 60"
        fi
        # The vertical broadcast shows the BRB card too instead of dropping -
        # once these settings have started on the camera at least once, so a
        # broken 9:16 setup can never keep the BRB screen off air either.
        VERTICAL_SKIP=0
        vertical_decide
        [ "$VERTICAL_PROVEN_SIG" = "$VERTICAL_SIG" ] || VERTICAL_ACTIVE=0
        if [ "$HARDWARE_ACCEL" = "true" ]; then
            final_filters=$(with_vertical_branch "$final_filters" hw)
        else
            final_filters=$(with_vertical_branch "$final_filters" cpu)
        fi
        vertical_output_args "$((INPUT_COUNT)):a"

        # Combine BRB Input + Overlay Inputs + Silent Audio (at the end)
        ffmpeg -hide_banner -loglevel warning $hw_init \
            $BRB_INPUT_OPTS $OVERLAY_INPUTS \
            -f lavfi -i anullsrc=channel_layout=stereo:sample_rate=44100 \
            -filter_complex "$final_filters" \
            -map "[vfinal]" -map $((INPUT_COUNT)):a \
            $video_codec "${KEYFRAME_ARGS[@]}" -c:a aac -b:a 128k \
            $FFMPEG_PROGRESS_ARG \
            $OUTPUT_EXTRA -f "$OUTPUT_FORMAT" "$OUTPUT_TARGET" "${VERT_OUT[@]}" 1>&2 2> >(scrub_key | tee -a "$FFMPEG_LOG" >&2) &
        echo $!
    }

    CURRENT_MODE="normal"
    FFMPEG_PID=""
    PAUSE_ANNOUNCED=0
    LAST_MTIME=""
    FROZEN_COUNT=0
    LAST_FRAME=""
    VIDEO_FROZEN_COUNT=0

    while true; do
        # Operator-requested stop: hold everything down until Start is pressed.
        if is_paused; then
            if [ -n "$FFMPEG_PID" ] && kill -0 $FFMPEG_PID 2>/dev/null; then
                log "[Control] Broadcast stopped by operator - terminating FFmpeg (PID $FFMPEG_PID)"
                stop_encoder "$FFMPEG_PID" 10
                note_encoder_exit
            fi
            if [ "$PAUSE_ANNOUNCED" != "1" ]; then
                log "[Control] Broadcast is STOPPED. Press Start in the Admin WebUI to resume."
                record_event "operator_stop" "warn" "Broadcast stopped by operator"
                echo "stopped" > "$STREAM_MODE_FILE"
                write_supervisor_state "stopped" 0 0 "Stopped by operator"
                PAUSE_ANNOUNCED=1
            fi
            FFMPEG_PID=""
            sleep 2
            continue
        fi
        if [ "$PAUSE_ANNOUNCED" = "1" ]; then
            log "[Control] Broadcast resumed by operator."
            record_event "operator_start" "success" "Broadcast resumed by operator"
            PAUSE_ANNOUNCED=0
            CURRENT_MODE="normal"
            echo "normal" > "$STREAM_MODE_FILE"
            rm -f "$RESTART_HOLD_FILE" "$RETRY_NOW_FILE"
            # A deliberate Start is a clean slate: no inherited backoff
            STARTUP_FAIL_COUNT=0
            OUTPUT_FAIL_COUNT=0
        fi

        if [ -z "$FFMPEG_PID" ] || ! kill -0 $FFMPEG_PID 2>/dev/null; then
            if [ "$CURRENT_MODE" = "normal" ]; then
                honor_restart_hold
                trim_ffmpeg_log
                rm -f "$RETRY_NOW_FILE"
                settle_before_reconnect
                write_supervisor_state "starting" "${STARTUP_FAIL_COUNT:-0}" 0 "Launching the encoder"
                # In THIS shell (the launch itself runs in a subshell): the
                # health checks below must use a camera URL replaced in the WebUI
                refresh_stream_facts
                # Give MediaMTX a moment to (re)connect the camera first
                wait_camera_relay 15
                decide_composite
                RETRY_COUNT=0
                while [ $RETRY_COUNT -lt 3 ]; do
                    AUDIO_MODE=$(cat "/config/audio_mode" 2>/dev/null || echo "muted")
                    # Generate music playlist if music mode is enabled
                    if [ "$AUDIO_MODE" = "music" ]; then
                        if ! generate_music_playlist; then
                            log "[Music] No music files available, falling back to muted"
                            AUDIO_MODE="muted"
                        fi
                    fi
                    rm -f "$FFMPEG_PROGRESS_FILE"; touch "$FFMPEG_PROGRESS_FILE"; LAST_MTIME=""; FROZEN_COUNT=0; LAST_FRAME=""; VIDEO_FROZEN_COUNT=0
                    vertical_decide
                    rm -f "$HWDEC_STATE_MAIN"
                    FFMPEG_PID=$(run_camera_ffmpeg "$AUDIO_MODE")
                    FFMPEG_START_TIME=$(date +%s)
                    sleep 2
                    if kill -0 $FFMPEG_PID 2>/dev/null; then break; fi
                    note_encoder_exit
                    log "Startup attempt $((RETRY_COUNT+1)) failed. Retrying in 2s..."
                    RETRY_COUNT=$((RETRY_COUNT+1))
                    # Never let the 9:16 output keep the 16:9 stream off air:
                    # the last attempt goes without it (sooner if FFmpeg
                    # blamed it).
                    if [ "$VERTICAL_ACTIVE" = "1" ] && { vertical_broke_start || [ $RETRY_COUNT -ge 2 ]; }; then
                        VERTICAL_SKIP=1
                    fi
                    [ $RETRY_COUNT -lt 3 ] && settle_before_reconnect
                done
                if ! kill -0 $FFMPEG_PID 2>/dev/null && composite_step_down; then
                    # Camera is fine but the GPU pipeline would not start: try
                    # the next pipeline down before blaming camera or ingest.
                    continue
                fi
                if ! kill -0 $FFMPEG_PID 2>/dev/null; then
                    # Diagnose WHICH leg failed before deciding what to do. The
                    # BRB screen publishes to the SAME output, so falling back
                    # when the *output* is broken just fails again instantly and
                    # hammers the ingest server in a tight loop.
                    STARTUP_FAIL_COUNT=$(( ${STARTUP_FAIL_COUNT:-0} + 1 ))
                    OUTPUT_SIDE=0
                    if ! check_youtube_ingest; then
                        log "[ERROR] Cannot reach the ${YT_SCHEME} ingest ${YT_HOST}:${YT_PORT}."
                        log "[ERROR] Nothing can be published until that endpoint is reachable from this container."
                        OUTPUT_SIDE=1
                    elif check_rtsp_basic && ! camera_relay_ready; then
                        log "[ERROR] The camera answers on $RTSP_HOST:$RTSP_PORT but its stream cannot be pulled"
                        log "[ERROR] (wrong credentials or path, or the camera is still booting) - see the [MediaMTX] lines above."
                    elif check_rtsp_basic; then
                        log "[ERROR] Camera AND ingest (${YT_HOST}:${YT_PORT}) are both reachable, but FFmpeg refused to start."
                        # Layer-by-layer probe distinguishes a TLS problem from a rejected key
                        python3 /ingest_probe.py --text "$YOUTUBE_URL" 2>/dev/null | while IFS= read -r _l; do log "$_l"; done
                        log "[ERROR] If the probe above says the ingest is fine, this is an output-side"
                        log "[ERROR] rejection: a bad/rotated stream key, a broadcast that is not live-ready,"
                        log "[ERROR] or another encoder already publishing with the same key."
                        log "[ERROR] Last FFmpeg output:"
                        tail -n 8 "$FFMPEG_LOG" 2>/dev/null | while IFS= read -r _l; do log "    $_l"; done
                        OUTPUT_SIDE=1
                    fi

                    if [ "$OUTPUT_SIDE" = "1" ]; then
                        BACKOFF=$(( STARTUP_FAIL_COUNT * 10 ))
                        [ $BACKOFF -gt 120 ] && BACKOFF=120
                        log "Staying in normal mode (BRB would hit the same output). Retry #$STARTUP_FAIL_COUNT in ${BACKOFF}s..."
                        record_event "encoder_fail" "error" "Publishing failed (attempt $STARTUP_FAIL_COUNT) - ingest reachable but refused; retrying in ${BACKOFF}s"
                        write_supervisor_state "retry_wait" "$STARTUP_FAIL_COUNT" "$(( $(date +%s) + BACKOFF ))" "$(last_ffmpeg_error)"
                        FFMPEG_PID=""
                        # Ends early on Stop or "Retry now"; a nudge also
                        # forgets the failure streak, the operator has
                        # presumably fixed something.
                        wait_or_nudge $BACKOFF || STARTUP_FAIL_COUNT=0
                        continue
                    fi

                    if [ "$FALLBACK_ENABLED" = "true" ]; then
                        log "Camera unreachable at startup. Switching to Fallback..."
                        record_event "camera_down" "error" "Camera unreachable at startup - showing BRB screen"
                        CURRENT_MODE="fallback"
                        echo "fallback" > "$STREAM_MODE_FILE"
                        FFMPEG_PID=$(run_fallback_ffmpeg)
                        FFMPEG_START_TIME=$(date +%s)
                    else
                        log "Startup failed and fallback is disabled. Retrying in 10s..."
                        write_supervisor_state "retry_wait" "$STARTUP_FAIL_COUNT" "$(( $(date +%s) + 10 ))" "$(last_ffmpeg_error)"
                        FFMPEG_PID=""
                        wait_or_nudge 10 || STARTUP_FAIL_COUNT=0
                        continue
                    fi
                fi
                if [ "$VERTICAL_SKIP" = "1" ] && kill -0 $FFMPEG_PID 2>/dev/null && [ "$CURRENT_MODE" = "normal" ]; then
                    # Started once the 9:16 output was left out: it was the cause.
                    echo "$VERTICAL_SIG" > "$VERTICAL_SUSPEND_FILE"
                    log "[Vertical] The encoder would not start with the 9:16 output - running 16:9 only. Save & Apply the vertical settings to try again."
                    record_event "vertical_suspended" "warn" "Vertical 9:16 output kept the encoder from starting - 16:9 only until the vertical settings are saved again"
                    vertical_status suspended "The encoder would not start with the 9:16 output. Save & Apply to try again."
                fi
                if [ "$VERTICAL_ACTIVE" = "1" ] && [ "$CURRENT_MODE" = "normal" ] && kill -0 $FFMPEG_PID 2>/dev/null; then
                    VERTICAL_PROVEN_SIG="$VERTICAL_SIG"
                fi
                VERTICAL_SKIP=0
                STARTUP_FAIL_COUNT=0
                echo $FFMPEG_PID > "/config/youtube_restreamer.pid"
                log "FFmpeg started (PID: $FFMPEG_PID)"
                record_event "encoder_start" "success" "Encoder started (PID $FFMPEG_PID, audio $AUDIO_MODE)"
                write_supervisor_state "$([ "$CURRENT_MODE" = "fallback" ] && echo fallback || echo running)" 0 0 ""
            else
                refresh_stream_facts
                settle_before_reconnect
                FFMPEG_PID=$(run_fallback_ffmpeg)
                FFMPEG_START_TIME=$(date +%s)
                echo $FFMPEG_PID > "/config/youtube_restreamer.pid"
                write_supervisor_state "fallback" 0 0 "${FALLBACK_REASON:-Camera unreachable - BRB screen on air}"
            fi
        fi

        LOOP_COUNT=0
        while kill -0 $FFMPEG_PID 2>/dev/null; do
            LOOP_COUNT=$((LOOP_COUNT + 1))

            # 1. ZOMBIE CHECK (mtime-based) - runs in BOTH modes: a wedged BRB
            # encoder used to go unrecovered for the whole camera outage since
            # neither this check nor the watchdog covered fallback mode.
            # FFmpeg rewrites the -progress file every ~0.5s; if its mtime stops
            # changing for 12 consecutive checks the encoder is frozen. (mtime is
            # used instead of file size so the file can be safely truncated below
            # without breaking detection.)
            # Skip frozen detection for first 5 seconds after startup (initialization time)
            FFMPEG_UPTIME=$(( $(date +%s) - FFMPEG_START_TIME ))
            if [ $FFMPEG_UPTIME -gt 5 ]; then
                CURRENT_MTIME=$(stat -c %Y "$FFMPEG_PROGRESS_FILE" 2>/dev/null || echo 0)
                if [ "$CURRENT_MTIME" = "$LAST_MTIME" ]; then
                    FROZEN_COUNT=$((FROZEN_COUNT + 1))
                    if [ $FROZEN_COUNT -ge 12 ]; then
                        log "[ERROR] FFmpeg FROZEN (no progress writes for 12s after ${FFMPEG_UPTIME}s uptime). Killing..."
                        record_event "encoder_fail" "error" "Encoder frozen (no progress for 12s) - restarting"
                        stop_encoder "$FFMPEG_PID" 3
                        break
                    fi
                else
                    FROZEN_COUNT=0
                    LAST_MTIME="$CURRENT_MTIME"
                fi
                # VIDEO-FRAME CHECK: with silent/music audio the progress
                # file keeps updating even if the camera video stalls, so
                # also require the video frame counter to advance.
                CURRENT_FRAME=$(tail -c 4096 "$FFMPEG_PROGRESS_FILE" 2>/dev/null | grep '^frame=' | tail -1 | cut -d= -f2)
                if [ -n "$CURRENT_FRAME" ] && [ "$CURRENT_FRAME" = "$LAST_FRAME" ]; then
                    VIDEO_FROZEN_COUNT=$((VIDEO_FROZEN_COUNT + 1))
                    if [ $VIDEO_FROZEN_COUNT -ge 30 ]; then
                        log "[ERROR] Video FROZEN at frame $CURRENT_FRAME for 30s (audio still flowing). Killing..."
                        record_event "encoder_fail" "error" "Video frozen at frame $CURRENT_FRAME while audio kept flowing - restarting"
                        stop_encoder "$FFMPEG_PID" 3
                        break
                    fi
                else
                    VIDEO_FROZEN_COUNT=0
                    LAST_FRAME="$CURRENT_FRAME"
                fi
                # Cap progress file growth on long runs (~10MB/day previously
                # grew unbounded in /config)
                if [ $((LOOP_COUNT % 3600)) -eq 0 ] && [ "$(wc -c < "$FFMPEG_PROGRESS_FILE" 2>/dev/null || echo 0)" -gt 10485760 ]; then
                    : > "$FFMPEG_PROGRESS_FILE"
                fi
            else
                # Still initializing, reset frozen counters
                FROZEN_COUNT=0
                LAST_MTIME=""
                VIDEO_FROZEN_COUNT=0
                LAST_FRAME=""
            fi

            # 1b. Operator stop request - leave the monitor loop at once
            if is_paused; then break; fi

            # 1c. GPU decoder check (every 3s): FFmpeg is alive and the frame
            # counter advances, but every picture fails to decode. The camera
            # itself is fine, so the usual camera checks never see this.
            if [ "$CURRENT_MODE" = "normal" ] && [ "$COMPOSITE_MODE" != "cpu" ] && [ $((LOOP_COUNT % 3)) -eq 0 ]; then
                if HWDEC_WHY=$(hw_decode_stuck "$HWDEC_STATE_MAIN"); then
                    note_gpu_decode_fault "$HWDEC_WHY"
                    stop_encoder "$FFMPEG_PID" 5
                    note_encoder_exit
                    FFMPEG_PID=""
                    if [ "$FALLBACK_ENABLED" = "true" ]; then
                        # BRB screen while the GPU is tested (step 3 below
                        # brings the camera back)
                        log "[Fallback] Showing the BRB screen while the GPU decoder is checked"
                        record_event "fallback_enter" "warn" "GPU video decoder stopped working - BRB screen live while it is checked"
                        GPU_RECOVERY=1
                        FALLBACK_REASON="GPU decoder fault - BRB screen on air while it is checked"
                        CURRENT_MODE="fallback"
                        echo "fallback" > "$STREAM_MODE_FILE"
                    else
                        gpu_fault_plain_restart
                    fi
                    break
                fi
            fi
            if [ "$CURRENT_MODE" = "normal" ] && [ "$COMPOSITE_MODE" = "cpu" ] && gpu_decode_hold_over; then
                log "[GPU] CPU decode period is over - restarting the encoder to go back to the GPU decoder"
                stop_encoder "$FFMPEG_PID" 10
                note_encoder_exit
                FFMPEG_PID=""
                break
            fi

            # 2. Audio Check
            if [ "$CURRENT_MODE" = "normal" ]; then
                NEW_AUDIO=$(cat "/config/audio_mode" 2>/dev/null || echo "muted")
                if [ "$NEW_AUDIO" != "$AUDIO_MODE" ]; then
                    log "Audio Change"
                    record_event "audio" "info" "Audio mode changed: $AUDIO_MODE -> $NEW_AUDIO"
                    # Confirm the old encoder is dead before respawning - two
                    # encoders on the same stream key glitch the YouTube ingest
                    stop_encoder "$FFMPEG_PID" 10
                    note_encoder_exit
                    FFMPEG_PID=""
                    break
                fi
            fi

            # 3. Connection Health Check (Every 3s)
            if [ $((LOOP_COUNT % 3)) -eq 0 ]; then
                if [ "$CURRENT_MODE" = "normal" ] && [ "$FALLBACK_ENABLED" = "true" ] && ! scene_on_air; then
                   if ! check_rtsp_basic; then
                       log "[Fallback] RTSP Ping Failed - Killing PID $FFMPEG_PID..."
                       record_event "camera_down" "error" "Camera stopped responding - switching to BRB screen"
                       stop_encoder "$FFMPEG_PID" 3
                       break
                   fi
                   # The camera host answers but its stream is gone (camera
                   # rebooting its encoder, publisher dropped): the relay
                   # knows at once, long before the 30s video-freeze check.
                   if ! camera_relay_ready; then
                       RELAY_LOST_COUNT=$(( ${RELAY_LOST_COUNT:-0} + 1 ))
                       if [ "$RELAY_LOST_COUNT" -ge 2 ]; then
                           log "[Fallback] Camera stream lost (host reachable, no stream) - Killing PID $FFMPEG_PID..."
                           record_event "camera_down" "error" "Camera stream lost - switching to BRB screen"
                           RELAY_LOST_COUNT=0
                           stop_encoder "$FFMPEG_PID" 3
                           break
                       fi
                   else
                       RELAY_LOST_COUNT=0
                   fi
                fi
                if [ "$CURRENT_MODE" = "fallback" ] && [ "$GPU_RECOVERY" = "1" ]; then
                   # BRB is on air for a GPU decoder fault, not a camera
                   # outage. Test the GPU behind it, then bring the camera back.
                   if ! camera_ready; then
                       # The camera went away as well: ordinary outage from here
                       GPU_RECOVERY=0
                       FALLBACK_REASON=""
                   elif [ "${FFMPEG_UPTIME:-0}" -ge "$GPU_RECOVERY_MIN_SECONDS" ]; then
                       gpu_recovery_decide
                       GPU_RECOVERY=0
                       FALLBACK_REASON=""
                       log "[Fallback] Decoder check done - leaving the BRB screen (PID $FFMPEG_PID) for the camera..."
                       stop_encoder "$FFMPEG_PID" 5
                       break
                   fi
                elif [ "$CURRENT_MODE" = "fallback" ] && ! scene_on_air; then
                   if camera_ready; then
                       log "[Fallback] RTSP Recovered! Killing BRB Stream (PID $FFMPEG_PID) to switch..."
                       record_event "camera_up" "success" "Camera came back - leaving BRB screen"
                       stop_encoder "$FFMPEG_PID" 5
                       break
                   fi
                fi
            fi

            # Heartbeat Logging every 10s
            if [ $((LOOP_COUNT % 10)) -eq 0 ] && [ "$CURRENT_MODE" = "normal" ]; then
                log "[Heartbeat] Monitoring Stream... PID:$FFMPEG_PID Uptime:${FFMPEG_UPTIME:-0}s"
            fi

            sleep 1
        done

        # FFmpeg Died/Killed Logic
        if [ -n "$FFMPEG_PID" ] && ! kill -0 $FFMPEG_PID 2>/dev/null; then
            wait $FFMPEG_PID 2>/dev/null; EXIT_CODE=$?
            note_encoder_exit
            # ffmpeg is spawned inside a command substitution subshell, so it is
            # not a job of this shell and wait reports 127 - don't log it as a
            # meaningful exit code.
            [ "$EXIT_CODE" = "127" ] && EXIT_CODE="n/a"
            if [ "$CURRENT_MODE" = "normal" ] && [ -f "$RESTART_HOLD_FILE" ]; then
                # Intentional restart (watchdog or WebUI/API) - skip the BRB
                # detour and respawn in normal mode; honor_restart_hold paces it.
                log "FFmpeg stopped for a managed restart (Code $EXIT_CODE). Respawning..."
                write_supervisor_state "retry_wait" 0 "$(cat "$RESTART_HOLD_FILE" 2>/dev/null || echo 0)" "Managed restart"
            elif [ "$CURRENT_MODE" = "normal" ] && [ "$FALLBACK_ENABLED" = "true" ]; then
                if camera_ready; then
                    # Camera is fine - the failure is output-side (YouTube
                    # ingest/encoder). The BRB stream pushes to the same output
                    # and would fail identically, so retry normal mode with a
                    # growing delay instead of flapping normal<->BRB at full
                    # speed against the RTMP endpoint.
                    if [ $(( $(date +%s) - ${FFMPEG_START_TIME:-0} )) -ge 60 ]; then OUTPUT_FAIL_COUNT=0; fi
                    OUTPUT_FAIL_COUNT=$(( ${OUTPUT_FAIL_COUNT:-0} + 1 ))
                    RETRY_DELAY=$((OUTPUT_FAIL_COUNT * 5)); [ $RETRY_DELAY -gt 60 ] && RETRY_DELAY=60
                    LAST_ERR=$(last_ffmpeg_error)
                    log "[Fallback] Stream died (Code $EXIT_CODE) but camera is reachable - output-side failure. Retrying normal mode in ${RETRY_DELAY}s..."
                    [ -n "$LAST_ERR" ] && log "[Fallback] Last FFmpeg output: $LAST_ERR"
                    record_event "encoder_retry" "warn" "Encoder exited after $(( $(date +%s) - ${FFMPEG_START_TIME:-0} ))s with the camera reachable (attempt $OUTPUT_FAIL_COUNT); retrying in ${RETRY_DELAY}s${LAST_ERR:+ - $LAST_ERR}"
                    write_supervisor_state "retry_wait" "$OUTPUT_FAIL_COUNT" "$(( $(date +%s) + RETRY_DELAY ))" "$LAST_ERR"
                    wait_or_nudge $RETRY_DELAY || OUTPUT_FAIL_COUNT=0
                else
                    log "[Fallback] Stream died (Code $EXIT_CODE). Switching..."
                    record_event "fallback_enter" "warn" "Encoder died and camera is unreachable - BRB screen live"
                    CURRENT_MODE="fallback"
                    echo "fallback" > "$STREAM_MODE_FILE"
                fi
            elif [ "$CURRENT_MODE" = "fallback" ]; then
                 if camera_ready; then
                     GPU_RECOVERY=0; FALLBACK_REASON=""
                     log "[Fallback] Ready. Switching to Normal..."
                     record_event "fallback_exit" "success" "Returning to the camera feed"
                     CURRENT_MODE="normal"
                     echo "normal" > "$STREAM_MODE_FILE"
                 else sleep 1; fi
            else sleep 2; fi
            FFMPEG_PID=""
        fi
    done

# ==============================================================================
#  MEDIAMTX MODE
# ==============================================================================
else
    if [ "$HARDWARE_ACCEL" = "true" ]; then
        HW_INIT="-init_hw_device vaapi=va:$VAAPI_DEVICE -filter_hw_device va"
        VIDEO_CODEC="-c:v h264_vaapi -b:v $VIDEO_BITRATE -maxrate $VIDEO_BITRATE -bufsize 28M -r $VIDEO_FPS -g $(($VIDEO_FPS * 2))"
    else
        HW_INIT=""
        VIDEO_CODEC="-c:v libx264 -preset $SOFTWARE_PRESET -crf $SOFTWARE_CRF -b:v $VIDEO_BITRATE -maxrate $VIDEO_BITRATE -bufsize 28M -r $VIDEO_FPS -g $(($VIDEO_FPS * 2))"
    fi
    # The local compositor's PID, so the WebUI's "Apply" can restart the process
    # that actually draws the overlays (youtube_restreamer.pid is only the
    # re-streaming leg in this mode).
    COMPOSITOR_PID_FILE="$WORKDIR/compositor.pid"

    # --- YouTube Restreamer (MediaMTX -> YouTube) ---
    # Restored: this second FFmpeg leg (documented in the README since v2.7)
    # was lost in the v2.8.3 refactor, so MediaMTX mode never actually pushed
    # to YouTube. It reads the composed local stream and re-encodes for YouTube,
    # with the same audio-mode support (muted / unmuted / music) as direct mode.
    if [ "$HAS_YOUTUBE_KEY" = "true" ]; then
        if [ ! -f "/config/audio_mode" ]; then echo "muted" > "/config/audio_mode"; fi
        (
            sleep 10
            if [ "$HARDWARE_ACCEL" = "true" ]; then
                YT_FILTERS="scale=${YOUTUBE_WIDTH}:${YOUTUBE_HEIGHT},format=nv12,hwupload"
                YT_HW_INIT="-init_hw_device vaapi=va:$VAAPI_DEVICE -filter_hw_device va"
                # The composed stream is our own H.264, which every VAAPI GPU
                # decodes: keep it on the GPU end to end (CPU fallback below).
                if [ "$HW_DECODE" != "false" ]; then
                    YT_FILTERS="scale_vaapi=w=${YOUTUBE_WIDTH}:h=${YOUTUBE_HEIGHT}:mode=hq:format=nv12"
                    YT_HW_INIT="$YT_HW_INIT $HWDEC_INPUT_ARGS"
                fi
                YT_CODEC="$YT_VAAPI_CODEC"
            else
                YT_FILTERS="scale=${YOUTUBE_WIDTH}:${YOUTUBE_HEIGHT}"
                YT_HW_INIT=""
                YT_CODEC="-c:v libx264 -preset $SOFTWARE_PRESET -b:v $YOUTUBE_BITRATE -maxrate $YOUTUBE_BITRATE -bufsize 9000k -g 60"
            fi
            # Loopback, no credentials: MediaMTX lets 127.0.0.1 read "live"
            LOCAL_URL="$LOCAL_OUTPUT_URL"
            while true; do
                if is_paused; then sleep 2; continue; fi
                honor_restart_hold
                refresh_stream_facts
                trim_ffmpeg_log
                AUDIO_MODE=$(cat "/config/audio_mode" 2>/dev/null || echo "muted")
                if [ "$AUDIO_MODE" = "music" ] && ! generate_music_playlist; then
                    log "[Restreamer] No music files available, falling back to muted"
                    AUDIO_MODE="muted"
                fi
                rm -f "$FFMPEG_PROGRESS_FILE"; touch "$FFMPEG_PROGRESS_FILE"
                if [ "$AUDIO_MODE" = "unmuted" ]; then
                    ffmpeg -hide_banner -loglevel warning $YT_HW_INIT -rtsp_transport tcp -i "$LOCAL_URL" \
                        -vf "$YT_FILTERS" -map 0:v:0 -map 0:a:0? $YT_CODEC "${KEYFRAME_ARGS[@]}" -c:a aac -b:a 128k -ac 2 \
                        $FFMPEG_PROGRESS_ARG $OUTPUT_EXTRA -f "$OUTPUT_FORMAT" "$OUTPUT_TARGET" 2> >(scrub_key | decode_guard "$HWDEC_STATE_RESTREAM" | tee -a "$FFMPEG_LOG" >&2) &
                elif [ "$AUDIO_MODE" = "music" ]; then
                    ffmpeg -hide_banner -loglevel warning $YT_HW_INIT -rtsp_transport tcp -i "$LOCAL_URL" \
                        -stream_loop -1 -f concat -safe 0 -i "$MUSIC_PLAYLIST" \
                        -vf "$YT_FILTERS" -map 0:v:0 -map 1:a $YT_CODEC "${KEYFRAME_ARGS[@]}" -c:a aac -b:a 128k -ac 2 \
                        $FFMPEG_PROGRESS_ARG $OUTPUT_EXTRA -f "$OUTPUT_FORMAT" "$OUTPUT_TARGET" 2> >(scrub_key | decode_guard "$HWDEC_STATE_RESTREAM" | tee -a "$FFMPEG_LOG" >&2) &
                else
                    ffmpeg -hide_banner -loglevel warning $YT_HW_INIT -rtsp_transport tcp -i "$LOCAL_URL" \
                        -f lavfi -i anullsrc=channel_layout=stereo:sample_rate=44100 \
                        -vf "$YT_FILTERS" -map 0:v:0 -map 1:a:0 $YT_CODEC "${KEYFRAME_ARGS[@]}" -c:a aac -b:a 128k \
                        $FFMPEG_PROGRESS_ARG $OUTPUT_EXTRA -f "$OUTPUT_FORMAT" "$OUTPUT_TARGET" 2> >(scrub_key | decode_guard "$HWDEC_STATE_RESTREAM" | tee -a "$FFMPEG_LOG" >&2) &
                fi
                YT_PID=$!
                YT_START=$(date +%s)
                echo $YT_PID > "/config/youtube_restreamer.pid"
                log "[Restreamer] YouTube leg started (PID: $YT_PID, audio: $AUDIO_MODE)"
                YT_LOOPS=0
                while kill -0 $YT_PID 2>/dev/null; do
                    if is_paused; then
                        log "[Control] Broadcast stopped by operator - terminating YouTube leg"
                        kill $YT_PID 2>/dev/null; break
                    fi
                    YT_LOOPS=$((YT_LOOPS + 1))
                    # GPU decoder stuck (see GPU DECODE GUARD): a new process cures it
                    if [ $((YT_LOOPS % 3)) -eq 0 ] && HWDEC_WHY=$(hw_decode_stuck "$HWDEC_STATE_RESTREAM"); then
                        log "[Restreamer] Hardware decoder stopped working ($HWDEC_WHY) - restarting the YouTube leg"
                        record_event "gpu_decode_fault" "warn" "GPU video decoder stopped working on the YouTube leg - restarted"
                        rm -f "$HWDEC_STATE_RESTREAM"
                        kill $YT_PID 2>/dev/null
                        break
                    fi
                    # Cap progress file growth on long runs (~hourly at 2s/loop)
                    if [ $((YT_LOOPS % 1800)) -eq 0 ] && [ "$(wc -c < "$FFMPEG_PROGRESS_FILE" 2>/dev/null || echo 0)" -gt 10485760 ]; then
                        : > "$FFMPEG_PROGRESS_FILE"
                    fi
                    NEW_AUDIO=$(cat "/config/audio_mode" 2>/dev/null || echo "muted")
                    if [ "$NEW_AUDIO" != "$AUDIO_MODE" ]; then
                        log "[Restreamer] Audio change ($AUDIO_MODE -> $NEW_AUDIO). Restarting YouTube leg..."
                        kill $YT_PID 2>/dev/null
                        break
                    fi
                    sleep 2
                done
                wait $YT_PID 2>/dev/null
                if [ "$HARDWARE_ACCEL" = "true" ] && [ "$YT_FILTERS" != "scale=${YOUTUBE_WIDTH}:${YOUTUBE_HEIGHT},format=nv12,hwupload" ] \
                    && [ $(( $(date +%s) - YT_START )) -lt 10 ] && ! is_paused \
                    && timeout 10 ffprobe -v error -rtsp_transport tcp -i "$LOCAL_URL" >/dev/null 2>&1 \
                    && ! probe_hw_decode "$LOCAL_URL" "[0:v]scale_vaapi=w=${YOUTUBE_WIDTH}:h=${YOUTUBE_HEIGHT}:mode=hq:format=nv12[out]"; then
                    log "[Restreamer] Leg died at once with VAAPI decode - decoding on the CPU from now on"
                    YT_FILTERS="scale=${YOUTUBE_WIDTH}:${YOUTUBE_HEIGHT},format=nv12,hwupload"
                    YT_HW_INIT="-init_hw_device vaapi=va:$VAAPI_DEVICE -filter_hw_device va"
                fi
                sleep 3
            done
        ) &
    fi

    while true; do
        # Local encoder: camera + overlays -> MediaMTX. The -progress file is
        # owned by the YouTube restreamer leg above (that's the stream the
        # watchdog cares about), so it is not written here.
        # The graph is rebuilt from disk on every launch - see build_filter_chain.
        refresh_stream_facts
        wait_camera_relay 15
        decide_composite
        prepare_camera_graph
        CAM_INPUT="$CAM_INPUT_ARGS"
        log "Overlay layout: $(layout_summary)"
        log "Pipeline: $(describe_composite)"
        if [ "$COMPOSITE_MODE" = "gpu" ]; then
            FINAL_FILTERS="${FILTER_CHAIN};[${LAST_V}]null[vfinal]"
        elif [ "$HARDWARE_ACCEL" = "true" ]; then
            FINAL_FILTERS="${FILTER_CHAIN};[${LAST_V}]format=nv12[soft_final];[soft_final]hwupload[vfinal]"
        else
            FINAL_FILTERS="${FILTER_CHAIN};[${LAST_V}]format=yuv420p[vfinal]"
        fi
        ffmpeg -hide_banner -loglevel warning $HW_INIT $CAM_INPUT $OVERLAY_INPUTS -filter_complex "$FINAL_FILTERS" -map "[vfinal]" -map 0:a? $VIDEO_CODEC -c:a copy -f rtsp -rtsp_transport tcp "$LOCAL_OUTPUT_URL" 2> >(scrub_key | decode_guard "$HWDEC_STATE_MAIN" >&2) &
        COMPOSITOR_PID=$!
        COMPOSITOR_START=$(date +%s)
        echo $COMPOSITOR_PID > "$COMPOSITOR_PID_FILE"
        # Watch the GPU decoder while it runs (see GPU DECODE GUARD)
        while kill -0 $COMPOSITOR_PID 2>/dev/null; do
            sleep 3
            if [ "$COMPOSITE_MODE" != "cpu" ] && HWDEC_WHY=$(hw_decode_stuck "$HWDEC_STATE_MAIN"); then
                note_gpu_decode_fault "$HWDEC_WHY"
                gpu_fault_plain_restart
                rm -f "$HWDEC_STATE_MAIN"
                stop_encoder "$COMPOSITOR_PID" 5
                COMPOSITOR_START=0
            elif [ "$COMPOSITE_MODE" = "cpu" ] && gpu_decode_hold_over; then
                log "[GPU] CPU decode period is over - restarting the compositor to go back to the GPU decoder"
                stop_encoder "$COMPOSITOR_PID" 10
                COMPOSITOR_START=0
            fi
        done
        wait $COMPOSITOR_PID 2>/dev/null
        rm -f "$COMPOSITOR_PID_FILE"
        # Died within seconds on a GPU pipeline while the camera is up: step
        # down a pipeline (if the re-probe agrees) rather than crash-looping.
        if [ $(( $(date +%s) - COMPOSITOR_START )) -lt 10 ]; then
            composite_step_down || true
        fi
        log "FFmpeg exited, restarting in 5 seconds..."
        sleep 5
    done
fi
