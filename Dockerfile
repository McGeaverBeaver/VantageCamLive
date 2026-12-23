FROM alpine:3.24

# Build arguments
ARG INCLUDE_INTEL=true
ARG ARCH=amd64
ARG MTX_VERSION=v1.22.1
ARG VERSION=2.16.0

# Image metadata
LABEL maintainer="Cook's Bay Labs <https://cooksbaylabs.dev>"
LABEL org.opencontainers.image.vendor="Cook's Bay Labs"
LABEL org.opencontainers.image.authors="Cook's Bay Labs <https://cooksbaylabs.dev>"
LABEL version="${VERSION}"
LABEL description="Automated 24/7 Live Stream Broadcaster with Weather, Smart Alerts & Self-Healing"
LABEL org.opencontainers.image.source="https://github.com/McGeaverBeaver/VantageCamLive"

# 0. Bring the base image's own packages (musl, busybox, ssl_client, ...) up
# to the newest security fixes at build time
RUN apk upgrade --no-cache

# 1. Install base dependencies (including shadow/su-exec for PUID/PGID support)
RUN apk add --no-cache \
    ffmpeg \
    bash \
    wget \
    curl \
    procps \
    coreutils \
    python3 \
    py3-pip \
    freetype \
    ttf-dejavu \
    tzdata \
    shadow \
    su-exec

# 2. Conditionally install Intel/VAAPI drivers
# Only installed if INCLUDE_INTEL=true (default)
RUN if [ "$INCLUDE_INTEL" = "true" ]; then \
        apk add --no-cache intel-media-driver libva-utils && \
        echo "Intel VAAPI drivers installed"; \
    else \
        echo "Skipping Intel drivers (software-only build)"; \
    fi

# Set VAAPI driver (only effective if Intel drivers are installed)
ENV LIBVA_DRIVER_NAME=iHD

# 3. Install Python libraries
# env_canada is pinned: its alert data structure changed incompatibly in the
# past (0.19 dropped the 'url' field weather.py once depended on) - bump the
# pin deliberately, together with weather.py. geopy/aiohttp arrive as its
# dependencies; ranges bound the rest for reproducible builds.
RUN pip3 install --break-system-packages --no-cache-dir \
    "requests>=2.31,<3" \
    "Pillow>=13.0,<14" \
    "env_canada==0.19.1" \
    "paho-mqtt>=1.6,<3" \
    "websockets>=12,<18"

# 4. Install MediaMTX
RUN echo "Downloading MediaMTX ${MTX_VERSION} for ${ARCH}..." && \
    wget --progress=dot -O mediamtx.tar.gz \
    https://github.com/bluenviron/mediamtx/releases/download/${MTX_VERSION}/mediamtx_${MTX_VERSION}_linux_${ARCH}.tar.gz 2>&1 | tail -5 && \
    tar -xzf mediamtx.tar.gz -C /usr/local/bin/ && \
    rm mediamtx.tar.gz && \
    echo "MediaMTX installed successfully"

# 5. Setup Entrypoint and Scripts
COPY start.sh /start.sh
COPY weather.py /weather.py
COPY audio_api.py /audio_api.py
COPY watchdog.py /watchdog.py
COPY admin_api.py /admin_api.py
COPY admin_ui.html /admin_ui.html
COPY internal/admin/login.html /login.html
COPY admin_auth.py /admin_auth.py
COPY overlay_layout.py /overlay_layout.py
COPY lake_facts.py /lake_facts.py
COPY chat_game.py /chat_game.py
COPY ingest_probe.py /ingest_probe.py
COPY youtube_api.py /youtube_api.py
COPY events.py /events.py
COPY sponsors.py /sponsors.py
COPY sun_times.py /sun_times.py
COPY scenes.py /scenes.py
COPY mqtt_bridge.py /mqtt_bridge.py
COPY scene_schedule.py /scene_schedule.py
COPY presence_rules.py /presence_rules.py
COPY ha_bridge.py /ha_bridge.py
COPY secrets_store.py /secrets_store.py
COPY redact.py /redact.py
COPY relays.py /relays.py
COPY rtmp_relay.py /rtmp_relay.py
COPY vertical_stream.py /vertical_stream.py
COPY decode_guard.py /decode_guard.py
COPY alert_titles.py /alert_titles.py
COPY broadcast_rollover.py /broadcast_rollover.py
COPY vertical_rescue.py /vertical_rescue.py
COPY public_snapshot.py /public_snapshot.py
RUN sed -i 's/\r$//' /secrets_store.py /redact.py /relays.py /rtmp_relay.py /vertical_stream.py /start.sh /weather.py /audio_api.py /watchdog.py /admin_api.py /overlay_layout.py /ingest_probe.py /youtube_api.py /events.py /sponsors.py /sun_times.py /scenes.py /mqtt_bridge.py /scene_schedule.py /presence_rules.py /ha_bridge.py \
    && chmod +x /start.sh /watchdog.py /admin_api.py /ingest_probe.py /scenes.py /mqtt_bridge.py /scene_schedule.py /presence_rules.py /ha_bridge.py

# 6. Create config directory and health check script
RUN mkdir -p /config /health

# 7. Create health check script that monitors FFmpeg output
COPY --chmod=755 <<'EOF' /health/check.sh
#!/bin/bash
# VantageCam Health Check - Monitors actual stream health, not just process existence
PROGRESS_FILE="/config/ffmpeg_progress.txt"
MAX_AGE=60  # Consider stale if progress file older than 60 seconds
PID_FILE="/config/youtube_restreamer.pid"

# Level 1: Check if Audio API is responding (basic container health)
if ! curl -sf http://localhost:9998/health > /dev/null 2>&1; then
    echo "FAIL: Audio API not responding"
    exit 1
fi

# A deliberately stopped broadcast is a healthy container, not a failed one.
if [ -f /config/stream_paused ]; then
    echo "OK (broadcast stopped by operator)"
    exit 0
fi

# The progress-file and PID checks below track the YouTube encoder leg; with
# no stream key there is nothing writing them and the container would sit
# permanently "unhealthy" (e.g. preview-only setups before going live).
# start.sh leaves this marker (the healthcheck cannot, and must not, read
# the secrets store or rely on a YOUTUBE_KEY variable).
if [ ! -f /tmp/vantagecam/youtube_leg ]; then
    echo "OK (no YouTube leg configured)"
    exit 0
fi

# Level 2: Check if FFmpeg process exists
if [ -f "$PID_FILE" ]; then
    PID=$(cat "$PID_FILE" 2>/dev/null)
    if [ -n "$PID" ] && ! kill -0 "$PID" 2>/dev/null; then
        # PID file exists but process is dead - unhealthy
        echo "FAIL: FFmpeg process (PID $PID) not running"
        exit 1
    fi
fi

# Level 3: Check FFmpeg progress file freshness (if streaming to YouTube)
if [ -f "$PROGRESS_FILE" ]; then
    FILE_AGE=$(($(date +%s) - $(stat -c %Y "$PROGRESS_FILE" 2>/dev/null || echo 0)))
    
    if [ "$FILE_AGE" -gt "$MAX_AGE" ]; then
        echo "FAIL: FFmpeg progress stale (${FILE_AGE}s old)"
        exit 1
    fi
    
    # Level 4: Check if frames are advancing (read only the tail - the
    # progress file can be large on long runs)
    FRAME=$(tail -c 8192 "$PROGRESS_FILE" 2>/dev/null | grep "^frame=" | tail -1 | cut -d= -f2)
    LAST_FRAME_FILE="/tmp/health_last_frame"
    
    if [ -n "$FRAME" ] && [ -f "$LAST_FRAME_FILE" ]; then
        LAST_FRAME=$(cat "$LAST_FRAME_FILE" 2>/dev/null)
        if [ "$FRAME" = "$LAST_FRAME" ] && [ "$FILE_AGE" -gt 15 ]; then
            echo "FAIL: FFmpeg stalled at frame $FRAME for ${FILE_AGE}s"
            exit 1
        fi
    fi
    
    # Save current frame for next check
    [ -n "$FRAME" ] && echo "$FRAME" > "$LAST_FRAME_FILE"
fi

echo "OK"
exit 0
EOF

# 8. Expose ports (8554 RTSP, 9997 public snapshot picture, 9998 Audio API, 9999 Admin WebUI)
EXPOSE 8554 9997 9998 9999

# 9. Health check - monitors actual stream health
# - interval: Check every 45 seconds
# - timeout: Allow 15 seconds for check to complete
# - start-period: Give 90 seconds for initial startup
# - retries: 3 failures before marking unhealthy
HEALTHCHECK --interval=45s --timeout=15s --start-period=90s --retries=3 \
    CMD /health/check.sh

# 10. Entrypoint
ENTRYPOINT ["/bin/bash", "-c", "export TZ=${WEATHER_TIMEZONE:-America/Toronto} && exec /start.sh"]