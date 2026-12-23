#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
VantageCam Self-Healing Watchdog v2.9
Monitors YouTube stream status and automatically recovers failed streams.
Also handles setting the broadcast to PUBLIC after recovery.

v2.9 Changes:
- Judges the stream with YouTube's own ingest health (liveStreams API) and
  the local encoder's progress, not only "is a broadcast active". When YouTube
  is receiving the data but has not put a broadcast live, restarting the
  encoder cannot help, so the watchdog stands by and says so instead of
  killing a healthy encoder every 15 minutes.
- Every freshly (re)started encoder gets the full startup grace before it is
  judged - previously only the container boot did, so a restart ordered by
  the operator or the supervisor could be killed again after one check.
- Stop/Start from the WebUI is honoured immediately, even mid-backoff.
- A failed recovery no longer rolls straight into the next one: the offline
  verdict has to be re-established, and after WATCHDOG_MAX_RECOVERIES futile
  restarts in a row the watchdog stops restarting an encoder that is healthy.
- Verification window default raised to 300s (YouTube can take minutes to
  start a broadcast) and polled at 10s to conserve API quota.
- The status endpoint (WATCHDOG_STATUS_URL) is now only a fallback for
  installs without YouTube API credentials.

v2.8.1 Changes:
- Added RTSP source health check before attempting recovery
- Extended verification window (120s default, configurable)
- Added verbose logging of status check responses
- Added RTSP_SOURCE logging at startup and during checks
- Added pre-flight RTSP connectivity test before FFmpeg restart
- Smarter recovery: won't restart if RTSP source is down
"""

import os
import sys
import time
import json
import signal
import random
import subprocess
import socket
import logging
from datetime import datetime, timedelta, timezone
from urllib.request import urlopen, Request
from urllib.error import URLError, HTTPError
from urllib.parse import urlencode, urlparse

# ==============================================================================
#  CONFIGURATION (from environment variables)
# ==============================================================================

# Watchdog settings
WATCHDOG_ENABLED = os.getenv("WATCHDOG_ENABLED", "true").lower() == "true"
STATUS_URL = os.getenv("WATCHDOG_STATUS_URL", "")
CHECK_INTERVAL = int(os.getenv("WATCHDOG_CHECK_INTERVAL", "30"))
INITIAL_DELAY = int(os.getenv("WATCHDOG_INITIAL_DELAY", "10"))
MAX_DELAY = int(os.getenv("WATCHDOG_MAX_DELAY", "900"))  # 15 minutes max
STABILITY_THRESHOLD = int(os.getenv("WATCHDOG_STABILITY_THRESHOLD", "30"))

# RTSP Source (for health checking)
import secrets_store  # noqa: E402  (secrets never come from os.environ directly)
import redact         # noqa: E402
import relays         # noqa: E402

# Only used for its host/port (TCP checks) and to log a masked form; probes
# go through the credential-free camera relay.
RTSP_SOURCE = secrets_store.get("rtsp_source")

# Verification settings
# YouTube can take several minutes to auto-start a broadcast after the ingest
# connects; a window shorter than that makes the watchdog kill a stream that
# was about to go live.
VERIFICATION_TIMEOUT = int(os.getenv("WATCHDOG_VERIFICATION_TIMEOUT", "300"))
VERIFICATION_POLL = 10  # seconds between status polls while verifying (quota)
RTSP_CHECK_ENABLED = os.getenv("WATCHDOG_RTSP_CHECK", "true").lower() == "true"
VERBOSE_LOGGING = os.getenv("WATCHDOG_VERBOSE", "true").lower() == "true"

# Startup grace - how long a freshly started encoder gets before "offline"
# counts against it. Applies to EVERY encoder start (boot, operator Start,
# supervisor respawn), not just the container boot. YouTube can take 3-5+
# minutes to recognize a new ingest.
STARTUP_DELAY = int(os.getenv("WATCHDOG_STARTUP_DELAY", "180"))  # Default 3 minutes

# How long the stream must stay "offline" (past the startup grace) before a
# recovery is attempted. YouTube's broadcast status lags the ingest, and the
# poll cache adds up to a minute on top; two quick polls are not evidence.
OFFLINE_GRACE = int(os.getenv("WATCHDOG_OFFLINE_GRACE", "120"))

# After this many consecutive recoveries that did not bring the stream back,
# the watchdog stops restarting an encoder that is locally healthy (running,
# frames advancing). Restarting a working encoder cannot fix a problem on the
# YouTube side, and each restart gives viewers another disconnect.
MAX_RECOVERIES = int(os.getenv("WATCHDOG_MAX_RECOVERIES", "3"))

# Cold restart: YouTube auto-starts a broadcast only when it sees the stream
# go INACTIVE and then ACTIVE again. After a dropped connection the encoder
# reconnects within seconds, YouTube re-attaches the data to the broadcast
# that already ended, and no new one is ever created ("receiving but not
# live"). The remedy is what operators did by hand: stop, wait until YouTube
# reports the stream inactive, start. These bound that wait and how often it
# is retried while the condition persists.
COLD_RESTART_MAX_GAP = int(os.getenv("WATCHDOG_COLD_RESTART_MAX_GAP", "180"))
COLD_RESTART_MARGIN = int(os.getenv("WATCHDOG_COLD_RESTART_MARGIN", "45"))
COLD_RESTART_INTERVAL = int(os.getenv("WATCHDOG_COLD_RESTART_INTERVAL", "600"))

# Go Live through the API. When YouTube has an upcoming broadcast bound to
# our stream and is receiving us but sits on "Preparing stream", this is the
# button a human would press in Studio. Attempted (at most this many times
# per episode) before a cold restart is considered.
GO_LIVE_ENABLED = os.getenv("WATCHDOG_GO_LIVE", "true").lower() == "true"
GO_LIVE_MAX_ATTEMPTS = int(os.getenv("WATCHDOG_GO_LIVE_ATTEMPTS", "2"))
# How long a broadcast may sit at "ready" with our ingest healthy before the
# watchdog presses Go Live instead of hoping auto-start will
GO_LIVE_READY_SECONDS = int(os.getenv("WATCHDOG_GO_LIVE_READY_SECONDS", "60"))
# Bind the upcoming broadcast to our stream when Studio has it on another key
REBIND_ENABLED = os.getenv("WATCHDOG_REBIND", "true").lower() == "true"
# When YouTube is receiving us, a cold restart has already failed and there
# is still no broadcast at all, create one ourselves (title/description copied
# from the channel's last broadcast, or YOUTUBE_BROADCAST_TITLE/DESCRIPTION),
# bind our stream to it and transition it live. This is the fully API-driven
# path that does not depend on Studio's auto-create at all.
CREATE_BROADCAST_ENABLED = os.getenv("WATCHDOG_CREATE_BROADCAST", "true").lower() == "true"
BROADCAST_TITLE = os.getenv("YOUTUBE_BROADCAST_TITLE", "")
BROADCAST_DESCRIPTION = os.getenv("YOUTUBE_BROADCAST_DESCRIPTION", "")
# Each failed cold restart in an episode doubles the silence after YouTube
# reports the stream inactive (45 -> 90 -> 180 -> 300s): operators report
# that a longer stop is what finally makes YouTube start a new broadcast.
COLD_RESTART_MAX_MARGIN = int(os.getenv("WATCHDOG_COLD_RESTART_MAX_MARGIN", "300"))

# The stream key, to look up YouTube's ingest health for OUR stream
YOUTUBE_KEY = secrets_store.get("youtube_key")

# YouTube API settings (for setting broadcast to PUBLIC)
YOUTUBE_CLIENT_ID = os.getenv("YOUTUBE_CLIENT_ID", "")
YOUTUBE_CLIENT_SECRET = secrets_store.get("youtube_client_secret")
YOUTUBE_REFRESH_TOKEN = secrets_store.get("youtube_refresh_token")

# Automatic visibility management: hide the broadcast from the public while it
# is showing the "We'll Be Right Back" screen, restore it once healthy again.
AUTO_VISIBILITY_ENABLED = os.getenv("AUTO_VISIBILITY_ENABLED", "false").lower() == "true"
OUTAGE_VISIBILITY = os.getenv("OUTAGE_VISIBILITY", "unlisted").lower()
HEALTHY_VISIBILITY = os.getenv("HEALTHY_VISIBILITY", "public").lower()
# Grace periods stop a brief camera blip from flapping the channel's visibility
OUTAGE_GRACE_SECONDS = int(os.getenv("OUTAGE_GRACE_SECONDS", "120"))
RECOVERY_GRACE_SECONDS = int(os.getenv("RECOVERY_GRACE_SECONDS", "120"))

# Discord notification settings
DISCORD_WEBHOOK_URL = secrets_store.get("discord_webhook_url")
DISCORD_USER_ID = os.getenv("DISCORD_USER_ID", "")  # For @mention alerts

# Internal paths
PID_FILE = "/config/youtube_restreamer.pid"
PROGRESS_FILE = "/config/ffmpeg_progress.txt"
WATCHDOG_STATE_FILE = "/config/watchdog_state.json"
LOG_FILE = "/config/watchdog.log"
STREAM_MODE_FILE = "/config/stream_mode"  # Tracks "normal" or "fallback"
STREAM_PAUSED_FILE = "/config/stream_paused"  # Operator stopped the broadcast
RESTART_HOLD_FILE = "/config/restart_hold"  # Epoch timestamp start.sh waits for before respawn

# ==============================================================================
#  LOGGING SETUP
# ==============================================================================

logging.basicConfig(
    level=logging.DEBUG if VERBOSE_LOGGING else logging.INFO,
    format='[%(asctime)s] [Watchdog] %(message)s',
    datefmt='%Y-%m-%d %H:%M:%S',
    handlers=[
        logging.StreamHandler(sys.stdout),
        logging.FileHandler(LOG_FILE, mode='a')
    ]
)
logger = logging.getLogger(__name__)
# Console and /config/watchdog.log both pass through the shared redaction
redact.install_logging_filter()

# ==============================================================================
#  RTSP SOURCE HEALTH CHECK (NEW)
# ==============================================================================

def parse_rtsp_url(rtsp_url):
    """Parse RTSP URL to extract host and port.

    Splits on the LAST '@' so passwords containing '@' or ':' don't shift
    the host."""
    try:
        host_part = rtsp_url.split('://', 1)[-1]
        # Split off credentials on the LAST '@'
        host_part = host_part.rsplit('@', 1)[-1]

        # Extract host and port
        host_port = host_part.split('/', 1)[0]

        if ':' in host_port:
            host, port = host_port.rsplit(':', 1)
            port = int(port)
        else:
            host = host_port
            port = 554  # Default RTSP port

        return host, port
    except Exception as e:
        logger.error(f"Failed to parse RTSP URL: {e}")
        return None, None


def mask_rtsp_url(url):
    """rtsp://***:***@host/path - the shared redaction helper's form."""
    return redact.mask_rtsp_url(url)


def check_rtsp_source_health():
    """
    Check if the RTSP source is reachable via TCP connection.
    Returns: 'healthy', 'unreachable', or 'unknown'
    """
    if not RTSP_SOURCE:
        logger.warning("RTSP_SOURCE not configured - skipping RTSP health check")
        return 'unknown'

    if not RTSP_CHECK_ENABLED:
        return 'unknown'

    host, port = parse_rtsp_url(RTSP_SOURCE)
    if not host:
        return 'unknown'

    # Mask credentials in log output
    safe_url = mask_rtsp_url(RTSP_SOURCE)

    logger.info(f"Checking RTSP source: {safe_url} ({host}:{port})")

    try:
        # TCP connection test with 10 second timeout
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        sock.settimeout(10)
        result = sock.connect_ex((host, port))
        sock.close()

        if result == 0:
            logger.info(f"RTSP source HEALTHY - TCP connection to {host}:{port} succeeded")
            return 'healthy'
        else:
            logger.warning(f"RTSP source UNREACHABLE - TCP connection to {host}:{port} failed (error: {result})")
            return 'unreachable'

    except socket.timeout:
        logger.warning(f"RTSP source UNREACHABLE - TCP connection to {host}:{port} timed out")
        return 'unreachable'
    except socket.gaierror as e:
        logger.warning(f"RTSP source UNREACHABLE - DNS resolution failed for {host}: {e}")
        return 'unreachable'
    except Exception as e:
        logger.error(f"RTSP health check error: {e}")
        return 'unknown'


def is_paused():
    """True when the operator stopped the broadcast from the Admin WebUI.

    A deliberate stop must not look like a failure: without this the watchdog
    would 'recover' the stream the operator just turned off.
    """
    return os.path.exists(STREAM_PAUSED_FILE)


def interruptible_sleep(seconds, step=1.0):
    """Sleep up to SECONDS, returning early (False) if the operator stops the
    broadcast meanwhile. Every long wait in this file goes through here so a
    Stop in the WebUI never has to wait out a 15-minute backoff."""
    deadline = time.time() + seconds
    while True:
        if is_paused():
            return False
        remaining = deadline - time.time()
        if remaining <= 0:
            return True
        time.sleep(min(step, remaining))


def encoder_age():
    """Seconds since the current encoder process started, or None if there is
    no running encoder. Read from /proc so it is exact even when the encoder
    was started by someone else (operator, supervisor respawn)."""
    pid = get_ffmpeg_pid()
    if not pid:
        return None
    try:
        with open(f"/proc/{pid}/stat") as f:
            fields = f.read().rsplit(")", 1)[1].split()
        starttime_ticks = int(fields[19])
        hertz = os.sysconf("SC_CLK_TCK")
        with open("/proc/uptime") as f:
            uptime = float(f.read().split()[0])
        return max(0.0, uptime - starttime_ticks / hertz)
    except (OSError, ValueError, IndexError):
        return None


def encoder_locally_healthy():
    """True when an encoder is running and its progress file is advancing -
    i.e. frames are being produced and written to the output."""
    if get_ffmpeg_pid() is None:
        return False
    return check_ffmpeg_progress() is not False


def rollover_in_progress():
    """True while broadcast_rollover.py is moving the stream to a new
    broadcast (it writes a hold file that expires by itself)."""
    try:
        import broadcast_rollover
        return broadcast_rollover.hold_active()
    except Exception:
        return False


def is_fallback_mode():
    """
    Check if VantageCam is currently in fallback mode (showing "We'll Be Right Back").
    In fallback mode, the watchdog should NOT try to restart FFmpeg since start.sh is handling it.
    """
    try:
        if os.path.exists(STREAM_MODE_FILE):
            with open(STREAM_MODE_FILE, 'r') as f:
                mode = f.read().strip()
                return mode == "fallback"
    except:
        pass
    return False


def check_rtsp_with_ffprobe():
    """
    More thorough RTSP check using ffprobe (if available).
    Returns: 'healthy', 'unreachable', or 'unknown'
    """
    if not RTSP_SOURCE:
        return 'unknown'

    try:
        # Use ffprobe with a short timeout to test RTSP stream
        result = subprocess.run(
            ['ffprobe', '-v', 'quiet', '-rtsp_transport', 'tcp',
             '-timeout', '5000000',  # 5 seconds in microseconds
             '-i', relays.camera_input_url(),
             '-show_entries', 'stream=codec_type',
             '-of', 'json'],
            capture_output=True,
            text=True,
            timeout=15
        )

        if result.returncode == 0:
            # Parse output to verify we got stream info
            try:
                data = json.loads(result.stdout)
                if data.get('streams'):
                    logger.info(f"RTSP ffprobe check: HEALTHY - Found {len(data['streams'])} stream(s)")
                    return 'healthy'
            except:
                pass
            logger.info("RTSP ffprobe check: HEALTHY - Stream accessible")
            return 'healthy'
        else:
            logger.warning(f"RTSP ffprobe check: UNREACHABLE - ffprobe returned {result.returncode}")
            if result.stderr:
                logger.debug(f"ffprobe stderr: {result.stderr[:200]}")
            return 'unreachable'

    except subprocess.TimeoutExpired:
        logger.warning("RTSP ffprobe check: UNREACHABLE - timed out after 15s")
        return 'unreachable'
    except FileNotFoundError:
        logger.debug("ffprobe not available, using TCP check only")
        return 'unknown'
    except Exception as e:
        logger.error(f"RTSP ffprobe check error: {e}")
        return 'unknown'

# ==============================================================================
#  DISCORD NOTIFICATIONS
# ==============================================================================

def send_discord_alert(title, message, color=16711680, mention_user=True):
    """
    Send an alert to Discord via webhook.
    color: 16711680 = red, 16776960 = yellow, 65280 = green
    """
    if not DISCORD_WEBHOOK_URL:
        return False

    try:
        # Build the message content
        content = ""
        if mention_user and DISCORD_USER_ID:
            content = f"<@{DISCORD_USER_ID}>"

        embed = {
            "title": title,
            "description": message,
            "color": color,
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "footer": {"text": "VantageCam Watchdog"}
        }

        payload = {
            "content": content,
            "embeds": [embed]
        }

        data = json.dumps(payload).encode()
        req = Request(DISCORD_WEBHOOK_URL, data=data, method='POST')
        req.add_header('Content-Type', 'application/json')
        req.add_header('User-Agent', 'VantageCam-Watchdog/2.8.1')

        with urlopen(req, timeout=10) as response:
            return response.status == 204

    except Exception as e:
        logger.error(f"Failed to send Discord alert: {e}")
        return False


def alert_credential_error(error_type, details):
    """Send Discord alert for credential/API errors"""
    messages = {
        'token_expired': {
            'title': '[ERROR] YouTube API Token Expired',
            'message': (
                '**Your YouTube refresh token has expired!**\n\n'
                'The watchdog cannot set streams to PUBLIC until you regenerate it.\n\n'
                '**To fix:**\n'
                '1. Go to [OAuth Playground](https://developers.google.com/oauthplayground)\n'
                '2. Use your OAuth credentials\n'
                '3. Authorize scope: `https://www.googleapis.com/auth/youtube`\n'
                '4. Copy the new Refresh Token\n'
                '5. Update `YOUTUBE_REFRESH_TOKEN` in your container\n\n'
                f'```{details}```'
            )
        },
        'invalid_credentials': {
            'title': '[ERROR] YouTube API Credentials Invalid',
            'message': (
                '**Your YouTube API credentials are invalid!**\n\n'
                'Check that `YOUTUBE_CLIENT_ID` and `YOUTUBE_CLIENT_SECRET` are correct.\n\n'
                f'```{details}```'
            )
        },
        'insufficient_scope': {
            'title': '[WARNING] YouTube API Scope Error',
            'message': (
                '**Your refresh token has insufficient permissions!**\n\n'
                'The token was generated with read-only scope.\n\n'
                '**To fix:**\n'
                '1. Go to [OAuth Playground](https://developers.google.com/oauthplayground)\n'
                '2. Enter scope manually: `https://www.googleapis.com/auth/youtube`\n'
                '3. Regenerate and update your refresh token\n\n'
                f'```{details}```'
            )
        },
        'api_error': {
            'title': '[ERROR] YouTube API Error',
            'message': f'**An error occurred with the YouTube API:**\n\n```{details}```'
        },
        'stream_offline': {
            'title': '[WARNING] Stream Went Offline',
            'message': (
                '**Your YouTube stream went offline!**\n\n'
                'The watchdog is attempting to recover the stream.\n\n'
                f'```{details}```'
            )
        },
        'stream_recovered': {
            'title': '[OK] Stream Recovered',
            'message': (
                '**Your YouTube stream is back online!**\n\n'
                f'```{details}```'
            )
        },
        'rtsp_down': {
            'title': '[ERROR] RTSP Source Unreachable',
            'message': (
                '**The camera RTSP source is unreachable!**\n\n'
                'The watchdog will wait for the source to come back online before attempting recovery.\n\n'
                f'```{details}```'
            )
        },
        'rtsp_recovered': {
            'title': '[OK] RTSP Source Recovered',
            'message': (
                '**The camera RTSP source is back online!**\n\n'
                'Proceeding with stream recovery.\n\n'
                f'```{details}```'
            )
        },
        'broadcast_not_live': {
            'title': '[WARNING] YouTube Is Receiving The Stream But Nothing Is Live',
            'message': (
                '**YouTube reports the ingest as healthy, yet no broadcast is live.**\n\n'
                'A cold restart (stop, wait for YouTube to see the stream end, start) did '
                'not bring a broadcast up, so the watchdog is standing by and will try '
                'another one later. Check YouTube Studio: the stream key needs a '
                'broadcast bound to it with **auto-start enabled**, or press **Go Live**.\n\n'
                f'```{details}```'
            )
        },
        'go_live': {
            'title': '[INFO] Pressing Go Live Through The API',
            'message': (
                '**YouTube is receiving the stream and has a broadcast ready, but is not starting it.**\n\n'
                'This is the "Preparing stream" state in Studio. The watchdog is transitioning the '
                'broadcast to live through the API - the same thing as pressing Go Live.\n\n'
                f'```{details}```'
            )
        },
        'broadcast_created': {
            'title': '[INFO] Created A Broadcast Through The API',
            'message': (
                '**YouTube was receiving the stream but had no broadcast for it, and a cold restart '
                'did not make it create one.**\n\n'
                'The watchdog created a broadcast itself, bound the stream to it and is taking it live.\n\n'
                f'```{details}```'
            )
        },
        'cold_restart': {
            'title': '[INFO] Cold Restart - Waiting For YouTube To Release The Stream',
            'message': (
                '**YouTube is receiving the stream but no broadcast is live.**\n\n'
                'This happens after a dropped connection: the encoder reconnects before '
                'YouTube has marked the stream inactive, so auto-start never fires. The '
                'watchdog is stopping the encoder, waiting for YouTube to see the stream '
                'end, then starting it again.\n\n'
                f'```{details}```'
            )
        },
        'restarts_not_helping': {
            'title': '[WARNING] Watchdog Standing By - Restarts Are Not Helping',
            'message': (
                '**Repeated encoder restarts did not bring the stream back.**\n\n'
                'The encoder is running and producing frames, so the problem is not here. '
                'The watchdog will not restart a healthy encoder again until the stream '
                'goes live, the encoder itself stalls, or you press Stop/Start.\n\n'
                f'```{details}```'
            )
        }
    }

    msg = messages.get(error_type, {
        'title': '[ALERT] VantageCam Alert',
        'message': details
    })

    # Use green color for recovery, red for errors, orange for warnings
    color = 65280 if 'recovered' in error_type else (16776960 if 'scope' in error_type or error_type in ('stream_offline', 'cold_restart', 'go_live', 'broadcast_created') else 16711680)

    send_discord_alert(msg['title'], msg['message'], color=color)

# ==============================================================================
#  STATE MANAGEMENT
# ==============================================================================

class WatchdogState:
    """Persistent state for the watchdog"""
    def __init__(self):
        self.attempt = 0
        self.last_healthy = None
        self.last_restart = None
        self.total_restarts = 0
        self.rtsp_was_down = False  # Track RTSP state for alerting
        # Diagnostics for the WebUI (not control inputs)
        self.standby = None          # reason string while restarts are suspended
        self.failed_recoveries = 0
        self.last_status = None
        self.ingest_health = None
        self.offline_since = None
        self.last_check = None
        self.cold_restarts = 0       # in the current not-live episode
        self.last_cold_restart = None
        self.go_live_attempts = 0    # in the current not-live episode
        self.last_go_live = None
        self.created_broadcasts = 0  # this process
        self.created_this_episode = 0
        self.ready_since = None      # when YouTube parked a bound broadcast at "ready"
        self.last_assessment = ""    # why Go Live did / did not apply
        self.load()

    def load(self):
        """Load state from disk.

        The backoff counter is deliberately NOT carried across a restart of the
        container: a persisted attempt count from an old incident (this has
        reached the hundreds in the wild) would put a freshly-booted container
        straight at the 15-minute maximum delay, so an operator who has just
        fixed the problem waits 15 minutes to find out. total_restarts is kept
        because it is a lifetime statistic, not a control input.
        """
        try:
            if os.path.exists(WATCHDOG_STATE_FILE):
                with open(WATCHDOG_STATE_FILE, 'r') as f:
                    data = json.load(f)
                    self.total_restarts = data.get('total_restarts', 0)
                    prior_attempt = data.get('attempt', 0)
                    if prior_attempt:
                        logger.info(f"Resetting backoff counter (was {prior_attempt} from a previous run)")
                    self.attempt = 0
                    if data.get('last_healthy'):
                        self.last_healthy = datetime.fromisoformat(data['last_healthy'])
                    if data.get('last_restart'):
                        self.last_restart = datetime.fromisoformat(data['last_restart'])
        except Exception as e:
            logger.warning(f"Could not load state: {e}")

    def save(self):
        """Save state to disk"""
        try:
            data = {
                'attempt': self.attempt,
                'total_restarts': self.total_restarts,
                'last_healthy': self.last_healthy.isoformat() if self.last_healthy else None,
                'last_restart': self.last_restart.isoformat() if self.last_restart else None,
                'standby': self.standby,
                'failed_recoveries': self.failed_recoveries,
                'last_status': self.last_status,
                'ingest_health': self.ingest_health,
                'offline_for': int(time.time() - self.offline_since) if self.offline_since else 0,
                'last_check': self.last_check,
                'cold_restarts': self.cold_restarts,
                'last_cold_restart': self.last_cold_restart,
                'go_live_attempts': self.go_live_attempts,
                'last_go_live': self.last_go_live,
                'created_broadcasts': self.created_broadcasts,
                'last_assessment': self.last_assessment,
            }
            with open(WATCHDOG_STATE_FILE, 'w') as f:
                json.dump(data, f)
        except Exception as e:
            logger.warning(f"Could not save state: {e}")

    def reset_backoff(self):
        """Reset backoff counter after stable connection"""
        self.attempt = 0
        self.last_healthy = datetime.now()
        self.save()

    def increment_attempt(self):
        """Increment attempt counter for backoff"""
        self.attempt += 1
        self.total_restarts += 1
        self.last_restart = datetime.now()
        self.save()

state = WatchdogState()


def record_event(event_type, message, level="info"):
    """Best-effort append to the shared event timeline."""
    try:
        import events
        events.record(event_type, message, level)
    except Exception:
        pass

# ==============================================================================
#  YOUTUBE API FUNCTIONS
# ==============================================================================

def get_access_token():
    """Get a fresh access token using the refresh token"""
    if not all([YOUTUBE_CLIENT_ID, YOUTUBE_CLIENT_SECRET, YOUTUBE_REFRESH_TOKEN]):
        logger.warning("YouTube API credentials not configured - cannot set stream to PUBLIC")
        return None

    try:
        data = urlencode({
            'client_id': YOUTUBE_CLIENT_ID,
            'client_secret': YOUTUBE_CLIENT_SECRET,
            'refresh_token': YOUTUBE_REFRESH_TOKEN,
            'grant_type': 'refresh_token'
        }).encode()

        req = Request('https://oauth2.googleapis.com/token', data=data, method='POST')
        req.add_header('Content-Type', 'application/x-www-form-urlencoded')

        with urlopen(req, timeout=10) as response:
            result = json.loads(response.read().decode())
            return result.get('access_token')

    except HTTPError as e:
        error_body = e.read().decode()
        try:
            error_data = json.loads(error_body)
            error_desc = error_data.get('error_description', error_data.get('error', 'Unknown error'))
        except:
            error_desc = error_body

        if e.code == 400:
            if 'invalid_grant' in error_body or 'Token has been expired' in error_body:
                logger.error("YouTube API: Refresh token EXPIRED! Regenerate it in OAuth Playground.")
                alert_credential_error('token_expired', error_desc)
            elif 'invalid_client' in error_body:
                logger.error("YouTube API: Invalid client credentials! Check CLIENT_ID and CLIENT_SECRET.")
                alert_credential_error('invalid_credentials', error_desc)
            else:
                logger.error(f"YouTube API: Bad request - {error_desc}")
                alert_credential_error('api_error', error_desc)
        elif e.code == 401:
            logger.error("YouTube API: Unauthorized - credentials are invalid!")
            alert_credential_error('invalid_credentials', error_desc)
        else:
            logger.error(f"YouTube API: HTTP {e.code} - {error_desc}")
            alert_credential_error('api_error', f"HTTP {e.code}: {error_desc}")
        return None

    except Exception as e:
        logger.error(f"Failed to get access token: {e}")
        return None


def get_active_broadcast(access_token):
    """Get the currently active broadcast ID and its privacy status"""
    try:
        params = urlencode({
            'part': 'id,status,snippet',
            'broadcastStatus': 'active',
            'broadcastType': 'all'
        })

        req = Request(f'https://www.googleapis.com/youtube/v3/liveBroadcasts?{params}')
        req.add_header('Authorization', f'Bearer {access_token}')

        with urlopen(req, timeout=10) as response:
            result = json.loads(response.read().decode())

            # Every live broadcast (the 16:9 one and, with the vertical
            # stream on, the 9:16 one)
            return [{
                'id': broadcast['id'],
                'title': broadcast['snippet']['title'],
                'privacy': broadcast['status']['privacyStatus']
            } for broadcast in (result.get('items') or [])]

    except Exception as e:
        logger.error(f"Failed to get active broadcast: {e}")
        return []


def set_broadcast_public(access_token, broadcast_id, title):
    """Set a broadcast to PUBLIC visibility"""
    try:
        # Only update the status - don't touch snippet fields on active broadcasts
        data = json.dumps({
            'id': broadcast_id,
            'status': {
                'privacyStatus': 'public'
            }
        }).encode()

        params = urlencode({'part': 'status'})
        req = Request(
            f'https://www.googleapis.com/youtube/v3/liveBroadcasts?{params}',
            data=data,
            method='PUT'
        )
        req.add_header('Authorization', f'Bearer {access_token}')
        req.add_header('Content-Type', 'application/json')

        with urlopen(req, timeout=10) as response:
            result = json.loads(response.read().decode())
            new_privacy = result.get('status', {}).get('privacyStatus')
            logger.info(f"Broadcast visibility updated to: {new_privacy}")
            return new_privacy == 'public'

    except HTTPError as e:
        error_body = e.read().decode()
        try:
            error_data = json.loads(error_body)
            error_msg = error_data.get('error', {}).get('message', error_body)
            error_reason = error_data.get('error', {}).get('errors', [{}])[0].get('reason', '')
        except:
            error_msg = error_body
            error_reason = ''

        if e.code == 401:
            logger.error("YouTube API: Access token expired or invalid!")
            alert_credential_error('token_expired', error_msg)
        elif e.code == 403:
            if 'insufficientPermissions' in error_body or 'ACCESS_TOKEN_SCOPE_INSUFFICIENT' in error_body:
                logger.error("YouTube API: Insufficient scope! Regenerate token with full youtube scope.")
                alert_credential_error('insufficient_scope', error_msg)
            else:
                logger.error(f"YouTube API: Forbidden - {error_msg}")
                alert_credential_error('api_error', f"403 Forbidden: {error_msg}")
        else:
            logger.error(f"Failed to set broadcast public: {e.code} - {error_msg}")
            alert_credential_error('api_error', f"HTTP {e.code}: {error_msg}")
        return False

    except Exception as e:
        logger.error(f"Failed to set broadcast public: {e}")
        return False


def ensure_broadcast_public():
    """Check if broadcast is public and set it if not"""
    access_token = get_access_token()
    if not access_token:
        return False

    broadcasts = get_active_broadcast(access_token)
    if not broadcasts:
        logger.warning("No active broadcast found")
        return False
    ok = True
    for broadcast in broadcasts:
        ok = _ensure_one_public(access_token, broadcast) and ok
    return ok


def _ensure_one_public(access_token, broadcast):
    logger.info(f"Active broadcast: '{broadcast['title']}' - Privacy: {broadcast['privacy']}")

    if broadcast['privacy'] == 'public':
        logger.info("Broadcast is already PUBLIC")
        return True

    logger.info(f"Broadcast is {broadcast['privacy'].upper()}, changing to PUBLIC...")
    success = set_broadcast_public(access_token, broadcast['id'], broadcast['title'])

    if success:
        send_discord_alert(
            "[OK] Broadcast Set to PUBLIC",
            f"**{broadcast['title']}**\n\nVisibility changed from `{broadcast['privacy']}` to `public`.",
            color=65280,  # Green
            mention_user=False
        )

    return success

# ==============================================================================
#  STREAM STATUS CHECKING (IMPROVED)
# ==============================================================================

def youtube_api_configured():
    return all([YOUTUBE_CLIENT_ID, YOUTUBE_CLIENT_SECRET, YOUTUBE_REFRESH_TOKEN])


def check_stream_status():
    """Is the stream live? Returns ('live' | 'offline' | 'error', snapshot).

    With YouTube API credentials the answer comes straight from YouTube
    through the snapshot cache shared with the admin API (one quota budget
    for both). The snapshot also carries YouTube's ingest health, which the
    recovery logic uses to tell "YouTube is not receiving us" from "YouTube
    receives us but has not started a broadcast". Without credentials the
    external status endpoint is polled as before.
    """
    if youtube_api_configured():
        import youtube_api
        snap = youtube_api.snapshot(stream_key=YOUTUBE_KEY)
        if not snap.get("available"):
            logger.warning(f"YouTube API unavailable: {snap.get('note')}")
            return 'error', snap
        b = snap.get("broadcast")
        ingest = snap.get("ingest") or {}
        health = ingest.get("health")
        if b and b.get("state") == "active":
            logger.info(f"Stream is LIVE ('{b.get('title', '')}', viewers: {b.get('viewers')}, "
                        f"ingest: {health or 'n/a'})")
            return 'live', snap
        detail = f"lifecycle={b.get('lifecycle')}" if b else "no active broadcast"
        logger.debug(f"Stream status: OFFLINE ({detail}, ingest: {health or 'n/a'})")
        return 'offline', snap
    return check_status_url(), None


def check_status_url():
    """
    Check if the stream is live by querying the PHP status endpoint.
    Returns: 'live', 'offline', or 'error'

    v2.8.1: Now logs full response for debugging
    """
    if not STATUS_URL:
        logger.warning("WATCHDOG_STATUS_URL not configured")
        return 'error'

    try:
        logger.debug(f"Checking status URL: {STATUS_URL}")
        req = Request(STATUS_URL)
        req.add_header('User-Agent', 'VantageCam-Watchdog/2.8.1')

        with urlopen(req, timeout=15) as response:
            raw_data = response.read().decode()
            data = json.loads(raw_data)
            status = data.get('status', 'unknown')

            # Log the full response for debugging
            if VERBOSE_LOGGING:
                viewers = data.get('viewers', 'N/A')
                title = data.get('title', 'N/A')
                logger.debug(f"Status API response: status={status}, viewers={viewers}, title={title}")

            if status == 'live':
                viewers = data.get('viewers', 0)
                logger.info(f"Stream is LIVE with {viewers} viewers")
                return 'live'
            elif status == 'offline':
                logger.debug("Stream status: OFFLINE")
                return 'offline'
            elif status == 'error':
                error_msg = data.get('message', 'Unknown error')
                logger.warning(f"Status API returned error: {error_msg}")
                return 'error'
            else:
                logger.warning(f"Unknown status from API: {status} (full response: {raw_data[:200]})")
                return 'error'

    except HTTPError as e:
        logger.error(f"HTTP error checking status: {e.code} - URL: {STATUS_URL}")
        return 'error'
    except URLError as e:
        logger.error(f"URL error checking status: {e.reason} - URL: {STATUS_URL}")
        return 'error'
    except json.JSONDecodeError as e:
        logger.error(f"Invalid JSON from status endpoint: {e}")
        return 'error'
    except Exception as e:
        logger.error(f"Error checking stream status: {e}")
        return 'error'


def check_ffmpeg_progress():
    """
    Check if FFmpeg is actually producing output by monitoring the progress file.
    Returns True if FFmpeg appears healthy, False if stalled, None if not available.
    """
    try:
        if not os.path.exists(PROGRESS_FILE):
            # Progress logging may be disabled - this is expected
            return None

        # Check file age
        file_age = time.time() - os.path.getmtime(PROGRESS_FILE)
        if file_age > 60:  # Progress file older than 60 seconds
            logger.warning(f"Progress file is {file_age:.0f}s old - FFmpeg may be stalled")
            return False

        # Check frame count advancement (read only the tail - the progress file
        # can grow large on long runs)
        with open(PROGRESS_FILE, 'rb') as f:
            f.seek(0, os.SEEK_END)
            size = f.tell()
            f.seek(max(0, size - 8192))
            content = f.read().decode('utf-8', 'replace')

        # Look for the most recent frame count
        frame = None
        for line in content.split('\n'):
            if line.startswith('frame='):
                try:
                    frame = int(line.split('=')[1])
                except ValueError:
                    continue
        if frame is not None:
            # Compare to last known frame
            last_frame_file = "/tmp/watchdog_last_frame"
            last_frame = 0
            if os.path.exists(last_frame_file):
                with open(last_frame_file, 'r') as f:
                    try:
                        last_frame = int(f.read().strip())
                    except ValueError:
                        pass

            # Save current frame
            with open(last_frame_file, 'w') as f:
                f.write(str(frame))

            # If frame hasn't advanced and file is > 10s old, stalled
            if frame == last_frame and file_age > 10:
                logger.warning(f"FFmpeg stalled at frame {frame}")
                return False

            logger.debug(f"FFmpeg progress: frame={frame}, age={file_age:.1f}s")
            return True

        return True  # Progress file exists but no frame info yet

    except Exception as e:
        logger.error(f"Error checking FFmpeg progress: {e}")
        return True  # Don't trigger restart on check errors

# ==============================================================================
#  STREAM RESTART FUNCTIONS
# ==============================================================================

def get_ffmpeg_pid():
    """Get the FFmpeg PID from the PID file (only if that PID is really an
    FFmpeg process - guards against stale files and PID reuse)."""
    try:
        if os.path.exists(PID_FILE):
            with open(PID_FILE, 'r') as f:
                pid = int(f.read().strip())
            with open(f"/proc/{pid}/cmdline", 'rb') as f:
                if b'ffmpeg' in f.read():
                    return pid
            logger.warning(f"PID file points to non-ffmpeg process {pid} - ignoring")
    except (ValueError, FileNotFoundError, OSError):
        pass
    return None


def stop_ffmpeg_gracefully():
    """
    Stop FFmpeg gracefully using SIGINT first, then SIGTERM, then SIGKILL.
    """
    pid = get_ffmpeg_pid()
    if not pid:
        logger.warning("No FFmpeg PID found")
        # Try to find FFmpeg by name
        try:
            result = subprocess.run(['pgrep', '-f', 'ffmpeg.*rtmp'], capture_output=True, text=True)
            if result.stdout.strip():
                pids = result.stdout.strip().split('\n')
                for p in pids:
                    try:
                        os.kill(int(p), signal.SIGINT)
                    except:
                        pass
                logger.info(f"Sent SIGINT to FFmpeg processes: {pids}")
                time.sleep(3)
        except:
            pass
        return

    logger.info(f"Stopping FFmpeg (PID: {pid}) gracefully...")

    try:
        # Step 1: SIGINT (like pressing 'q')
        os.kill(pid, signal.SIGINT)
        logger.info("Sent SIGINT to FFmpeg")

        # Wait up to 5 seconds for graceful shutdown
        for _ in range(10):
            time.sleep(0.5)
            try:
                os.kill(pid, 0)  # Check if still running
            except ProcessLookupError:
                logger.info("FFmpeg stopped gracefully")
                return

        # Step 2: SIGTERM
        logger.warning("FFmpeg didn't stop, sending SIGTERM...")
        os.kill(pid, signal.SIGTERM)

        # Wait up to 3 more seconds
        for _ in range(6):
            time.sleep(0.5)
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                logger.info("FFmpeg stopped after SIGTERM")
                return

        # Step 3: SIGKILL (last resort)
        logger.warning("FFmpeg still running, sending SIGKILL...")
        os.kill(pid, signal.SIGKILL)
        time.sleep(1)
        logger.info("FFmpeg killed")

    except ProcessLookupError:
        logger.info("FFmpeg already stopped")
    except Exception as e:
        logger.error(f"Error stopping FFmpeg: {e}")


def get_backoff_delay():
    """
    Calculate backoff delay with exponential increase and jitter.
    """
    # Cap the exponent: a persisted attempt counter in the hundreds would
    # otherwise overflow float conversion and crash the watchdog loop.
    base_delay = INITIAL_DELAY * (2 ** min(state.attempt, 20))

    # Add jitter (+/-30%)
    jitter = base_delay * 0.3
    delay = base_delay + random.uniform(-jitter, jitter)

    # Cap at max delay
    delay = min(delay, MAX_DELAY)

    return int(delay)


def wait_for_rtsp_source(max_wait=300):
    """
    Wait for RTSP source to become available.
    Returns True if source came back, False if timed out.

    v2.8.1: New function to wait for camera to come back online
    """
    if not RTSP_SOURCE or not RTSP_CHECK_ENABLED:
        return True

    logger.info(f"Waiting up to {max_wait}s for RTSP source to become available...")
    start_time = time.time()
    check_count = 0

    while (time.time() - start_time) < max_wait:
        check_count += 1

        # Try TCP check first (faster)
        tcp_status = check_rtsp_source_health()

        if tcp_status == 'healthy':
            # Double-check with ffprobe if TCP succeeded
            ffprobe_status = check_rtsp_with_ffprobe()
            if ffprobe_status == 'healthy':
                logger.info(f"RTSP source recovered after {check_count} checks ({time.time() - start_time:.0f}s)")

                # Alert if it was previously down
                if state.rtsp_was_down:
                    alert_credential_error('rtsp_recovered',
                        f"Camera RTSP source is back online after {time.time() - start_time:.0f} seconds")
                    state.rtsp_was_down = False

                return True
            elif ffprobe_status == 'unknown':
                # ffprobe not available, trust TCP check
                logger.info(f"RTSP source recovered (TCP check) after {check_count} checks")
                if state.rtsp_was_down:
                    alert_credential_error('rtsp_recovered',
                        f"Camera RTSP source is back online after {time.time() - start_time:.0f} seconds")
                    state.rtsp_was_down = False
                return True

        # Wait 10 seconds between checks
        elapsed = time.time() - start_time
        logger.info(f"RTSP source still unreachable (check #{check_count}, {elapsed:.0f}s elapsed)")
        if not interruptible_sleep(10):
            logger.info("Operator stopped the broadcast - abandoning the RTSP wait")
            return False

    logger.warning(f"RTSP source did not recover within {max_wait}s")
    return False


def restart_stream():
    """
    Initiate stream restart by stopping FFmpeg and letting start.sh restart it.
    Returns True if a restart was actually initiated, False if it was skipped
    (e.g. RTSP source still down) so the caller can skip verification.
    """
    logger.info("=" * 50)
    logger.info("INITIATING STREAM RESTART")
    logger.info("=" * 50)

    # Check RTSP source health before restarting (and before inflating the
    # backoff counter - a skipped restart is not an attempt)
    if RTSP_CHECK_ENABLED and RTSP_SOURCE:
        logger.info("Checking RTSP source health before restart...")
        rtsp_status = check_rtsp_source_health()

        if rtsp_status == 'unreachable':
            logger.warning("RTSP source is unreachable - waiting for it to come back...")

            # Send alert if this is first detection
            if not state.rtsp_was_down:
                safe_url = mask_rtsp_url(RTSP_SOURCE)

                alert_credential_error('rtsp_down',
                    f"RTSP Source: {safe_url}\n"
                    f"The watchdog will wait for the camera to come back online.")
                state.rtsp_was_down = True

            # Wait for RTSP to come back (up to 5 minutes)
            if not wait_for_rtsp_source(300):
                logger.warning("RTSP source still unreachable - will retry on next loop")
                return False
        else:
            logger.info("RTSP source is healthy, proceeding with restart")

    # If FFmpeg is not running at all, start.sh is already in its own retry
    # loop. Killing nothing and then imposing a restart hold would only freeze
    # a supervisor that is actively trying to recover.
    if is_paused():
        logger.info("Broadcast is stopped by the operator - not restarting.")
        return False

    if get_ffmpeg_pid() is None:
        logger.info("FFmpeg is not running - start.sh is already retrying startup. "
                    "Skipping watchdog restart (no hold imposed).")
        return False

    state.increment_attempt()
    logger.info(f"Attempt #{state.attempt} - Total restarts: {state.total_restarts}")

    # Calculate backoff delay
    delay = get_backoff_delay()
    logger.info(f"Calculated backoff delay: {delay} seconds")

    # Publish the hold so start.sh's supervision loop actually waits out the
    # backoff before respawning FFmpeg (previously it restarted instantly,
    # making the exponential backoff a no-op).
    try:
        with open(RESTART_HOLD_FILE, 'w') as f:
            f.write(str(int(time.time() + delay)))
    except OSError as e:
        logger.warning(f"Could not write restart hold file: {e}")

    # Stop FFmpeg
    stop_ffmpeg_gracefully()

    # Wait for backoff period (start.sh honors the hold file in parallel).
    # A Stop from the WebUI ends the wait at once.
    logger.info(f"Waiting {delay} seconds before allowing FFmpeg restart...")
    if not interruptible_sleep(delay):
        logger.info("Operator stopped the broadcast during the backoff - restart abandoned")
        try:
            os.remove(RESTART_HOLD_FILE)
        except OSError:
            pass
        return False

    # FFmpeg will auto-restart via start.sh loop
    logger.info("FFmpeg should auto-restart via start.sh loop")
    logger.info("=" * 50)
    return True


def go_live(broadcast, ingest):
    """Transition an upcoming broadcast that our stream feeds to 'live' - the
    API equivalent of Studio's Go Live button. Returns True once YouTube has
    accepted the transition (the caller verifies it actually went live)."""
    import youtube_api
    bid = broadcast.get("id")
    lifecycle = broadcast.get("lifecycle")
    title = broadcast.get("title", "")
    logger.info("=" * 50)
    logger.info(f"GO LIVE via API: '{title}' ({bid}) is {lifecycle}, stream "
                f"{ingest.get('stream_status')}/{ingest.get('health')}")
    logger.info("=" * 50)
    record_event("watchdog", f"Pressing Go Live through the API for '{title}' (was {lifecycle})", "warn")
    alert_credential_error('go_live', f"'{title}' lifecycle {lifecycle}; ingest {ingest.get('health')}. "
                                      f"Attempt #{state.go_live_attempts}")
    state.last_go_live = int(time.time())
    state.save()
    yt = youtube_api.client()

    def wait_for(statuses, limit=60):
        waited = 0
        while waited < limit:
            if not interruptible_sleep(10):
                return None
            waited += 10
            b = yt.get_broadcast(bid)
            if b is None:
                return None
            if b.get("lifecycle") in statuses:
                return b.get("lifecycle")
        return yt.get_broadcast(bid).get("lifecycle")

    try:
        if lifecycle in ("ready", "created"):
            # With a monitor stream the broadcast must pass through 'testing'
            # first; without one 'live' is allowed straight away. The flag
            # is not always reported, so fall back to the two-step path when
            # the direct transition is refused.
            if broadcast.get("monitor_stream"):
                logger.info("Monitor stream enabled - transitioning to testing first")
                yt.transition(bid, "testing")
                now_state = wait_for(("testing", "live", "liveStarting"))
                logger.info(f"Lifecycle after testing transition: {now_state}")
            try:
                new = yt.transition(bid, "live")
            except youtube_api.YouTubeError as e:
                if "invalidTransition" not in e.message and "transition" not in e.message.lower():
                    raise
                logger.info(f"Direct live transition refused ({e.message}) - trying via testing")
                yt.transition(bid, "testing")
                wait_for(("testing", "live", "liveStarting"))
                new = yt.transition(bid, "live")
        elif lifecycle in ("testing", "testStarting"):
            new = yt.transition(bid, "live")
        else:
            logger.info(f"Lifecycle {lifecycle} is not something Go Live applies to")
            return False
        logger.info(f"Go Live accepted - lifecycle now {new}")
        record_event("watchdog", f"Go Live accepted for '{title}' (lifecycle {new})", "success")
        youtube_api.invalidate_snapshot()
        return True
    except youtube_api.YouTubeError as e:
        logger.warning(f"Go Live via API failed: {e.message}")
        record_event("watchdog", f"Go Live via the API failed: {e.message}", "error")
        youtube_api.invalidate_snapshot()
        return False


def create_broadcast(ingest):
    """Create a broadcast, bind our stream to it, and hand it to go_live().
    Returns the new broadcast record, or None."""
    import youtube_api
    yt = youtube_api.client()
    title, description, privacy, dvr, latency = BROADCAST_TITLE, BROADCAST_DESCRIPTION, HEALTHY_VISIBILITY, None, None
    template = None
    try:
        for status in ("upcoming", "completed"):
            items = yt.list_broadcasts(status, 3)
            if items:
                template = items[0]
                break
    except youtube_api.YouTubeError as e:
        logger.warning(f"Could not read a template broadcast: {e.message}")
    if template:
        if not title and template.get("title"):
            # During a weather alert the previous broadcast carries the alert
            # title: a new broadcast starts from the normal one
            import alert_titles
            normal = alert_titles.title_for_new_broadcast(template["title"])
            if normal:
                logger.info(f"Template title is a weather-alert title - using the normal title '{normal}'")
                title = normal
        title = title or template.get("title") or ""
        description = description or template.get("description") or ""
        dvr, latency = template.get("dvr"), template.get("latency")
        if template.get("privacy") in youtube_api.PRIVACY_CHOICES and not AUTO_VISIBILITY_ENABLED:
            privacy = template["privacy"]
    if not title:
        title = "Live stream"
    logger.info("=" * 50)
    logger.info(f"CREATE BROADCAST: '{title}' ({privacy}), bound to stream {ingest.get('id')}"
                + (f", modelled on '{template.get('title', '')}'" if template else ""))
    logger.info("=" * 50)
    try:
        b = yt.insert_broadcast(title, description, privacy, dvr=dvr, latency=latency)
        logger.info(f"Created broadcast {b['id']} ({b.get('lifecycle')})")
        if ingest.get("id"):
            b = yt.bind_broadcast(b["id"], ingest["id"])
            logger.info(f"Bound stream {ingest['id']} - lifecycle {b.get('lifecycle')}")
        record_event("watchdog", f"Created broadcast '{title}' through the API and bound the stream", "warn")
        alert_credential_error('broadcast_created', f"'{title}' ({privacy}) - {b.get('watch_url')}")
        state.created_broadcasts += 1
        state.created_this_episode += 1
        state.save()
    except youtube_api.YouTubeError as e:
        state.created_this_episode += 1      # a refusal counts too - do not hammer insert
        state.save()
        logger.error(f"Creating/binding a broadcast failed: {e.message}")
        record_event("watchdog", f"Creating a broadcast through the API failed: {e.message}", "error")
        return None
    if template and template.get("thumbnail"):
        try:
            yt.copy_thumbnail(template["thumbnail"], b["id"])
            logger.info("Copied the previous broadcast's thumbnail")
        except Exception as e:
            logger.info(f"Thumbnail not copied ({getattr(e, 'message', e)}) - YouTube will use a frame")
    youtube_api.invalidate_snapshot()
    return b


def rebind_broadcast(broadcast, ingest):
    import youtube_api
    yt = youtube_api.client()
    try:
        b = yt.bind_broadcast(broadcast["id"], ingest["id"])
        logger.info(f"Rebound '{b.get('title', '')}' from stream {broadcast.get('bound_stream_id')} "
                    f"to ours ({ingest['id']}) - lifecycle {b.get('lifecycle')}")
        record_event("watchdog", f"Bound our stream to '{b.get('title', '')}' (was on another stream key)", "warn")
        youtube_api.invalidate_snapshot()
        return b
    except youtube_api.YouTubeError as e:
        logger.warning(f"Rebinding the broadcast failed: {e.message}")
        record_event("watchdog", f"Binding our stream to the broadcast failed: {e.message}", "error")
        return None


def cold_restart(reason):
    """Stop the encoder, wait until YouTube reports the stream inactive, then
    let start.sh relaunch it. Returns True when a relaunch was released.

    A quick reconnect re-attaches to the broadcast that already ended and
    YouTube never auto-starts a new one; only an inactive -> active transition
    of the stream does that. This is the automated form of the operator's
    Stop, wait, Start.
    """
    import youtube_api
    if is_paused():
        return False
    if get_ffmpeg_pid() is None:
        logger.info("Cold restart requested but no encoder is running - start.sh is already relaunching")
        return False

    logger.info("=" * 50)
    logger.info(f"COLD RESTART: {reason}")
    margin = min(COLD_RESTART_MAX_MARGIN, COLD_RESTART_MARGIN * (2 ** min(state.cold_restarts, 6)))
    logger.info(f"Stopping the encoder and waiting up to {COLD_RESTART_MAX_GAP}s for YouTube "
                f"to report the stream inactive, then {margin}s more "
                f"(cold restart #{state.cold_restarts + 1} this episode)")
    logger.info("=" * 50)
    record_event("watchdog", f"Cold restart: {reason}", "warn")
    alert_credential_error('cold_restart', reason)
    state.total_restarts += 1
    state.last_restart = datetime.now()
    state.cold_restarts += 1
    state.last_cold_restart = int(time.time())
    state.save()

    # Hold the supervisor until released below (or until the cap expires)
    try:
        with open(RESTART_HOLD_FILE, 'w') as f:
            f.write(str(int(time.time() + COLD_RESTART_MAX_GAP + margin + 30)))
    except OSError as e:
        logger.warning(f"Could not write restart hold file: {e}")
    stop_ffmpeg_gracefully()

    started = time.time()
    released = False
    while time.time() - started < COLD_RESTART_MAX_GAP:
        if not interruptible_sleep(15):
            logger.info("Operator stopped the broadcast during the cold restart - abandoned")
            try:
                os.remove(RESTART_HOLD_FILE)
            except OSError:
                pass
            return False
        try:
            snap = youtube_api.snapshot(stream_key=YOUTUBE_KEY, max_age=0)
        except Exception as e:
            logger.warning(f"Cold restart: YouTube poll failed ({e}) - still waiting")
            continue
        ingest = snap.get("ingest") or {}
        waited = int(time.time() - started)
        if not snap.get("available"):
            logger.warning(f"Cold restart: YouTube API unavailable ({snap.get('note')}) after {waited}s")
            continue
        if (not ingest or ingest.get("stream_status") != "active"
                or (ingest.get("health") in (None, "noData") and waited >= 60)):
            logger.info(f"Cold restart: YouTube reports the stream "
                        f"{ingest.get('stream_status') or 'gone'}/{ingest.get('health') or 'n/a'} after {waited}s")
            released = True
            break
        logger.info(f"Cold restart: YouTube still reports the stream {ingest.get('stream_status')}/"
                    f"{ingest.get('health')} after {waited}s - waiting")
    if not released:
        logger.warning(f"Cold restart: YouTube never reported the stream inactive within "
                       f"{COLD_RESTART_MAX_GAP}s - relaunching anyway")
    logger.info(f"Cold restart: holding the encoder down {margin}s more so YouTube fully releases the stream")
    if not interruptible_sleep(margin):
        return False
    try:
        os.remove(RESTART_HOLD_FILE)
    except OSError:
        pass
    logger.info("Cold restart: hold released - start.sh relaunches the encoder now")
    return True


def verify_stream_recovery():
    """
    Wait for stream to come back online and verify stability.
    Returns True if stream recovered successfully, False otherwise.

    v2.9: 300s default window, 10s polls, abandoned at once on operator Stop
    """
    logger.info("Waiting 20 seconds for stream to stabilize...")
    if not interruptible_sleep(20):
        return False

    max_wait = VERIFICATION_TIMEOUT
    logger.info(f"Verifying stream status for up to {max_wait} seconds...")
    stable_count = 0
    needed = max(1, -(-STABILITY_THRESHOLD // VERIFICATION_POLL))  # ceil
    started = time.time()

    while time.time() - started < max_wait:
        status, snap = check_stream_status()
        state.last_status = status
        state.ingest_health = ingest_health(snap)
        state.last_check = int(time.time())
        state.save()

        if status == 'live':
            stable_count += 1
            logger.info(f"Stream LIVE (stable count: {stable_count}/{needed})")
            if stable_count >= needed:
                logger.info("[OK] Stream verified stable!")
                return True
        else:
            stable_count = 0  # Reset if not live
            logger.info(f"Stream status: {status} ({int(time.time() - started)}s into verification, "
                        f"ingest: {state.ingest_health or 'n/a'})")
            # YouTube created the broadcast but parks it at "ready"
            # ("Preparing stream"): once it has sat there for a minute it is
            # not going to start by itself - hand it to Go Live right away
            # instead of waiting out the window and the offline grace.
            if snap and GO_LIVE_ENABLED and not is_paused():
                verdict, why = __import__("youtube_api").go_live_assessment(snap.get("broadcast"), snap.get("ingest"))
                if verdict in ("go_live", "rebind"):
                    state.ready_since = state.ready_since or time.time()
                    if time.time() - state.ready_since >= GO_LIVE_READY_SECONDS:
                        logger.info(f"Broadcast is ready but YouTube is not starting it ({why}) - "
                                    f"leaving verification early for Go Live")
                        return "go_live"
                else:
                    state.ready_since = None

        if not interruptible_sleep(VERIFICATION_POLL):
            logger.info("Operator stopped the broadcast - verification abandoned")
            return False

    logger.warning("Stream did not recover within verification window")
    return False


def ingest_health(snap):
    """YouTube's ingest health from a snapshot: good | ok | bad | noData | None."""
    if not snap:
        return None
    ingest = snap.get("ingest") or {}
    return ingest.get("health")


def validate_youtube_credentials():
    """
    Validate YouTube API credentials on startup.
    Returns True if valid or not configured, False if configured but invalid.
    """
    if not all([YOUTUBE_CLIENT_ID, YOUTUBE_CLIENT_SECRET, YOUTUBE_REFRESH_TOKEN]):
        logger.info("YouTube API: Not configured (auto-PUBLIC disabled)")
        return True  # Not configured is OK - feature is optional

    logger.info("YouTube API: Validating credentials...")

    token = get_access_token()
    if not token:
        logger.error("YouTube API: CREDENTIAL VALIDATION FAILED!")
        logger.error("YouTube API: The watchdog will continue but cannot set streams to PUBLIC.")
        logger.error("YouTube API: Check the errors above and fix your credentials.")
        return False

    logger.info("YouTube API: Credentials validated successfully!")
    return True


def validate_discord_webhook():
    """
    Validate Discord webhook on startup by sending a test message.
    """
    if not DISCORD_WEBHOOK_URL:
        logger.info("Discord Alerts: Not configured")
        return True

    logger.info("Discord Alerts: Testing webhook...")

    success = send_discord_alert(
        "VantageCam Watchdog Started",
        "The self-healing watchdog is now monitoring your stream.\n\n"
        f"**Configuration:**\n"
        f"- Startup delay: {STARTUP_DELAY}s\n"
        f"- Check interval: {CHECK_INTERVAL}s\n"
        f"- Verification timeout: {VERIFICATION_TIMEOUT}s\n"
        f"- RTSP health check: {'Enabled' if RTSP_CHECK_ENABLED else 'Disabled'}\n"
        f"- Verbose logging: {'Enabled' if VERBOSE_LOGGING else 'Disabled'}",
        color=65280,  # Green
        mention_user=False
    )

    if success:
        logger.info("Discord Alerts: Webhook validated successfully!")
    else:
        logger.warning("Discord Alerts: Could not send test message - check webhook URL")

    return success

# ==============================================================================
#  MAIN WATCHDOG LOOP
# ==============================================================================

class VisibilityManager:
    """Keeps the broadcast's YouTube visibility in step with stream health.

    Nobody wants viewers arriving from search at a "technical difficulties"
    card. While the BRB screen has been up longer than the grace period the
    broadcast is moved to OUTAGE_VISIBILITY, and once the real camera feed has
    been back for the recovery grace period it is restored.
    """

    def __init__(self):
        self.enabled = AUTO_VISIBILITY_ENABLED
        self.state = "healthy"          # or "outage"
        self.since = time.time()
        self.restore_to = None          # visibility observed before the outage
        self.last_error_log = 0

    def _client(self):
        import youtube_api
        return youtube_api.client()

    def _apply(self, target, reason):
        import youtube_api
        try:
            yt = self._client()
            broadcast = yt.get_active_broadcast()
            if not broadcast:
                return False
            if broadcast["privacy"] == target:
                return True
            yt.set_privacy(broadcast["id"], target)
            logger.info(f"Visibility: {broadcast['privacy']} -> {target} ({reason})")
            record_event("visibility", f"Visibility {broadcast['privacy']} -> {target} ({reason})", "info")
            send_discord_alert("Broadcast visibility changed",
                               f"**{broadcast['title']}**\n\n`{broadcast['privacy']}` -> `{target}`\n{reason}",
                               color=16776960, mention_user=False)
            return True
        except youtube_api.YouTubeError as e:
            # Log at most once a minute - a missing token should not spam
            if time.time() - self.last_error_log > 60:
                logger.warning(f"Visibility change failed: {e.message}")
                self.last_error_log = time.time()
            return False

    def _observe_current(self):
        import youtube_api
        try:
            b = self._client().get_active_broadcast()
            return b["privacy"] if b else None
        except youtube_api.YouTubeError:
            return None

    def update(self, in_outage):
        """Call once per watchdog cycle with the current health verdict."""
        if not self.enabled:
            return
        now = time.time()
        desired_state = "outage" if in_outage else "healthy"
        if desired_state != self.state:
            self.state = desired_state
            self.since = now
            return                       # start the grace timer, act later
        held = now - self.since
        if self.state == "outage" and held >= OUTAGE_GRACE_SECONDS:
            if self.restore_to is None:
                current = self._observe_current()
                # Never "restore" to the outage value itself
                self.restore_to = current if current and current != OUTAGE_VISIBILITY else HEALTHY_VISIBILITY
            if self._apply(OUTAGE_VISIBILITY, f"stream unhealthy for {int(held)}s"):
                self.since = now + 10**6     # applied - do not repeat until state flips
        elif self.state == "healthy" and held >= RECOVERY_GRACE_SECONDS and self.restore_to:
            target = self.restore_to
            if self._apply(target, f"stream healthy for {int(held)}s"):
                self.restore_to = None
                self.since = now + 10**6


def run_watchdog():
    """Main watchdog loop"""
    if not WATCHDOG_ENABLED:
        logger.info("Watchdog is DISABLED (WATCHDOG_ENABLED=false)")
        return

    if not STATUS_URL and not youtube_api_configured():
        logger.error("Neither YouTube API credentials nor WATCHDOG_STATUS_URL are set - "
                     "watchdog cannot function")
        return

    # Mask RTSP credentials for logging
    safe_rtsp = mask_rtsp_url(RTSP_SOURCE)

    logger.info("=" * 50)
    logger.info("VANTAGECAM SELF-HEALING WATCHDOG v2.9 STARTED")
    logger.info("=" * 50)
    if youtube_api_configured():
        logger.info("Status source: YouTube Data API (direct)"
                    + (f"; fallback URL ignored: {STATUS_URL}" if STATUS_URL else ""))
    else:
        logger.info(f"Status source: {STATUS_URL}")
    logger.info(f"RTSP Source: {safe_rtsp or 'Not configured'}")
    logger.info(f"Check interval: {CHECK_INTERVAL}s")
    logger.info(f"Initial delay: {INITIAL_DELAY}s")
    logger.info(f"Max backoff delay: {MAX_DELAY}s")
    logger.info(f"Stability threshold: {STABILITY_THRESHOLD}s")
    logger.info(f"Verification timeout: {VERIFICATION_TIMEOUT}s")
    logger.info(f"Startup grace (every encoder start): {STARTUP_DELAY}s")
    logger.info(f"Offline grace before recovery: {OFFLINE_GRACE}s")
    logger.info(f"Max futile recoveries before standing by: {MAX_RECOVERIES}")
    logger.info(f"Cold restart: wait up to {COLD_RESTART_MAX_GAP}s for YouTube to release the stream, "
                f"+{COLD_RESTART_MARGIN}s doubling per attempt up to {COLD_RESTART_MAX_MARGIN}s; "
                f"retried every {COLD_RESTART_INTERVAL}s while not live")
    logger.info(f"Go Live via API: {'on' if GO_LIVE_ENABLED else 'off'} ({GO_LIVE_MAX_ATTEMPTS} attempts); "
                f"rebind: {'on' if REBIND_ENABLED else 'off'}; create broadcast: "
                f"{'on' if CREATE_BROADCAST_ENABLED else 'off'}")
    if VERIFICATION_TIMEOUT < 300:
        logger.warning(f"WATCHDOG_VERIFICATION_TIMEOUT={VERIFICATION_TIMEOUT}s is shorter than the time "
                       f"YouTube can take to start a broadcast - recoveries may be judged failed too early. "
                       f"300s is recommended (remove the variable to use the default).")
    logger.info(f"RTSP health check: {'Enabled' if RTSP_CHECK_ENABLED else 'Disabled'}")
    logger.info(f"Verbose logging: {'Enabled' if VERBOSE_LOGGING else 'Disabled'}")
    logger.info("=" * 50)

    # Validate Discord webhook first (so we can alert on credential errors)
    validate_discord_webhook()

    # Validate YouTube credentials
    validate_youtube_credentials()

    # Check RTSP source at startup
    if RTSP_CHECK_ENABLED and RTSP_SOURCE:
        logger.info("Performing initial RTSP source health check...")
        rtsp_status = check_rtsp_source_health()
        logger.info(f"Initial RTSP status: {rtsp_status}")

    logger.info("=" * 50)

    # Initial delay to let everything start up (the per-encoder startup grace
    # in the loop below covers restarts; this one just avoids a burst of
    # pointless polls while the container is still booting)
    if GO_LIVE_ENABLED and youtube_api_configured():
        # The vertical 9:16 broadcast gets the same Go Live help as the main one
        try:
            import vertical_rescue
            vertical_rescue.start()
            logger.info("Vertical broadcast recovery: on")
        except Exception as e:
            logger.warning(f"Vertical broadcast recovery could not start: {e}")
    logger.info(f"Waiting {STARTUP_DELAY} seconds for initial stream startup...")
    interruptible_sleep(STARTUP_DELAY)

    visibility = VisibilityManager()
    if visibility.enabled:
        logger.info(f"Auto-visibility: {OUTAGE_VISIBILITY} during outages, "
                    f"{HEALTHY_VISIBILITY} when healthy "
                    f"(grace {OUTAGE_GRACE_SECONDS}s/{RECOVERY_GRACE_SECONDS}s)")

    consecutive_offline = 0
    consecutive_live = 0
    last_public_check = datetime.now() - timedelta(hours=1)  # Force initial check
    alerted_offline = False  # Track if we've already sent offline alert
    was_paused = False

    def enter_standby(reason, detail):
        """Suspend restarts and say why - once per episode."""
        if state.standby != reason:
            state.standby = reason
            logger.warning(f"STANDING BY ({reason}): {detail}")
            record_event("watchdog_standby", f"Watchdog standing by: {detail}", "warn")
            alert_credential_error(reason, detail)
        state.save()

    def clear_counters():
        nonlocal consecutive_offline, consecutive_live
        consecutive_offline = 0
        consecutive_live = 0
        state.offline_since = None
        state.failed_recoveries = 0
        state.standby = None
        state.cold_restarts = 0
        state.last_cold_restart = None
        state.go_live_attempts = 0
        state.created_this_episode = 0
        state.ready_since = None

    while True:
        try:
            if is_paused():
                if not was_paused:
                    logger.info("Broadcast is stopped by the operator - watchdog standing down")
                    was_paused = True
                    clear_counters()
                    state.attempt = 0
                    state.last_status = "stopped"
                    state.save()
                time.sleep(CHECK_INTERVAL)
                continue
            if was_paused:
                # Operator pressed Start: this is a fresh start, judged afresh.
                # The encoder-age grace below gives YouTube the full startup
                # window before "offline" means anything.
                was_paused = False
                logger.info(f"Broadcast resumed by the operator - counters reset, "
                            f"giving the new encoder {STARTUP_DELAY}s before judging it")
                clear_counters()
                state.attempt = 0
                state.save()

            now = time.time()
            status, snap = check_stream_status()
            health = ingest_health(snap)
            state.last_status = status
            state.ingest_health = health
            state.last_check = int(now)

            # A broadcast is "unhealthy" for visibility purposes when the BRB
            # screen is up, or YouTube says offline.
            if status == 'offline' and rollover_in_progress():
                # A broadcast rollover is handing the stream over to a fresh
                # broadcast: a recovery now would fight it. The hold ends by
                # itself, so a rollover that went wrong is still rescued.
                logger.info("Broadcast rollover in progress - not treating this check as an outage")
                state.save()
                interruptible_sleep(CHECK_INTERVAL)
                continue

            visibility.update(in_outage=(is_fallback_mode() or status == 'offline'))

            if status == 'live':
                # Stream is healthy
                if consecutive_offline > 0:
                    logger.info(f"Stream recovered! Was offline for {consecutive_offline} checks")
                    if alerted_offline:
                        alert_credential_error('stream_recovered',
                            f"Stream back online after {consecutive_offline} offline checks.\n"
                            f"Total restarts this session: {state.total_restarts}")
                        alerted_offline = False
                if state.standby:
                    logger.info(f"Stream is live again - leaving standby ({state.standby})")
                    record_event("watchdog_resume", "Stream live again - watchdog resumed", "success")
                consecutive_offline = 0
                consecutive_live += 1
                state.offline_since = None
                state.failed_recoveries = 0
                state.standby = None
                state.cold_restarts = 0
                state.go_live_attempts = 0
                state.created_this_episode = 0
                state.ready_since = None

                if state.attempt == 0:
                    state.reset_backoff()  # Refresh last_healthy timestamp
                elif consecutive_live * CHECK_INTERVAL >= STABILITY_THRESHOLD:
                    # Only reset the backoff after the stream has stayed live
                    # for the stability window (a single lucky poll used to
                    # reset it immediately, defeating the threshold)
                    state.reset_backoff()
                    logger.info("Backoff counter reset after stable connection")
                else:
                    state.save()

                # Periodically check/set broadcast to PUBLIC (every 5 minutes while live)
                if (datetime.now() - last_public_check).total_seconds() > 300:
                    ensure_broadcast_public()
                    last_public_check = datetime.now()

            elif status == 'offline':
                consecutive_offline += 1
                consecutive_live = 0
                if state.offline_since is None:
                    state.offline_since = now
                age = encoder_age()
                offline_for = int(now - state.offline_since)
                # A broadcast YouTube created and then parked at "ready" with
                # our ingest healthy is not going to start by itself. After
                # GO_LIVE_READY_SECONDS of that, the grace periods no longer
                # apply: it is time to press Go Live.
                import youtube_api
                verdict_now, _why_now = youtube_api.go_live_assessment((snap or {}).get("broadcast"),
                                                                       (snap or {}).get("ingest"))
                if verdict_now in ("go_live", "rebind") and health in ("good", "ok", "bad"):
                    state.ready_since = state.ready_since or now
                else:
                    state.ready_since = None
                ready_long = bool(state.ready_since) and (now - state.ready_since >= GO_LIVE_READY_SECONDS)

                if age is not None and age < STARTUP_DELAY and not ready_long:
                    # Somebody (operator, supervisor, this watchdog) just
                    # started an encoder. YouTube needs minutes to create and
                    # auto-start a broadcast; judging it now kills it before
                    # it ever had the chance to go live.
                    logger.info(f"Stream OFFLINE but the encoder started {int(age)}s ago - "
                                f"waiting out the {STARTUP_DELAY}s startup grace "
                                f"(ingest: {health or 'n/a'})")
                    state.offline_since = now  # the clock starts after the grace
                    state.save()

                elif is_fallback_mode():
                    # start.sh is handling camera recovery; the BRB encoder is
                    # what is (or is not) on air, nothing here can help.
                    logger.info("In fallback mode - start.sh is handling camera recovery, "
                                "skipping watchdog restart")
                    consecutive_offline = 0
                    state.offline_since = None
                    state.save()

                elif (consecutive_offline < 2 or offline_for < OFFLINE_GRACE) and not ready_long:
                    logger.warning(f"Stream OFFLINE for {offline_for}s (grace {OFFLINE_GRACE}s, "
                                   f"check {consecutive_offline}, ingest: {health or 'n/a'}"
                                   + (f", broadcast ready for {int(now - state.ready_since)}s" if state.ready_since else "") + ")")
                    state.save()

                elif (snap or {}).get("broadcast") and (snap["broadcast"].get("lifecycle") == "liveStarting"):
                    # YouTube is in the middle of starting it - leave it alone
                    logger.info("Broadcast is liveStarting on YouTube - waiting for it to go live")
                    state.save()

                elif health in ("good", "ok", "bad"):
                    # YouTube IS receiving our data, yet no broadcast is live.
                    # Nearly always: the encoder reconnected after a drop
                    # before YouTube marked the stream inactive, so auto-start
                    # never fired. A plain restart repeats the mistake; a cold
                    # restart (stop, wait for inactive, start) is the fix.
                    reasons = (snap.get('ingest') or {}).get('reasons') or []
                    detail = (f"Offline for {offline_for}s while YouTube reports the ingest as '{health}'"
                              + (f" ({', '.join(reasons)})" if reasons else "")
                              + f". Encoder running: {get_ffmpeg_pid() is not None}.")
                    import youtube_api
                    b = snap.get("broadcast") or None
                    ingest = snap.get("ingest") or {}
                    verdict, why = youtube_api.go_live_assessment(b, ingest)
                    state.last_assessment = f"{verdict}: {why}"
                    logger.info(f"Go Live assessment: {verdict} - {why}")
                    due = (state.last_cold_restart is None
                           or now - state.last_cold_restart >= COLD_RESTART_INTERVAL)
                    # The broadcast Studio keeps is on another stream key:
                    # bind ours to it, then it is an ordinary Go Live.
                    if verdict == "rebind" and REBIND_ENABLED and not is_fallback_mode():
                        nb = rebind_broadcast(b, ingest)
                        if nb:
                            b, verdict = nb, "go_live"
                    # No broadcast at all and YouTube did not create one even
                    # after a cold restart: make one and take it live.
                    elif (verdict == "no_broadcast" and CREATE_BROADCAST_ENABLED and ingest.get("id")
                          and state.cold_restarts >= 1 and state.created_this_episode < 2
                          and not is_fallback_mode()):
                        nb = create_broadcast(ingest)
                        if nb:
                            b, verdict = nb, "go_live"
                    can_go_live = GO_LIVE_ENABLED and verdict == "go_live"
                    if can_go_live and state.go_live_attempts < GO_LIVE_MAX_ATTEMPTS and not is_fallback_mode():
                        state.go_live_attempts += 1
                        if state.standby:
                            state.standby = None
                        if go_live(b, ingest) and verify_stream_recovery():
                            consecutive_offline = 0
                            state.offline_since = None
                            state.failed_recoveries = 0
                            state.cold_restarts = 0
                            state.go_live_attempts = 0
                            state.ready_since = None
                            state.save()
                            logger.info("[OK] Go Live through the API brought the broadcast live")
                            record_event("watchdog_resume", "Go Live through the API brought the broadcast live", "success")
                            interruptible_sleep(10)
                            ensure_broadcast_public()
                            last_public_check = datetime.now()
                            alert_credential_error('stream_recovered',
                                f"Broadcast live again after Go Live through the API.\n"
                                f"Total restarts this session: {state.total_restarts}")
                            alerted_offline = False
                        else:
                            consecutive_offline = 0
                            state.offline_since = None
                            state.save()
                            logger.warning(f"Go Live attempt #{state.go_live_attempts} did not bring the "
                                           f"broadcast live - re-evaluating from scratch")
                    elif due and not is_fallback_mode():
                        if state.standby:
                            state.standby = None
                        verify_result = cold_restart(detail) and verify_stream_recovery()
                        if verify_result is True:
                            consecutive_offline = 0
                            state.offline_since = None
                            state.failed_recoveries = 0
                            state.cold_restarts = 0
                            state.go_live_attempts = 0
                            state.ready_since = None
                            state.save()
                            logger.info("[OK] Cold restart brought the broadcast live")
                            record_event("watchdog_resume", "Cold restart brought the broadcast live", "success")
                            interruptible_sleep(10)
                            ensure_broadcast_public()
                            last_public_check = datetime.now()
                            alert_credential_error('stream_recovered',
                                f"Broadcast live again after a cold restart.\n"
                                f"Total restarts this session: {state.total_restarts}")
                            alerted_offline = False
                        else:
                            consecutive_offline = 0
                            state.offline_since = None
                            state.save()
                            logger.warning("Cold restart did not bring a broadcast live - "
                                           "re-evaluating from scratch")

                    else:
                        wait_left = int(COLD_RESTART_INTERVAL - (now - (state.last_cold_restart or now)))
                        enter_standby('broadcast_not_live',
                                      detail + f" Assessment: {why}. Go Live attempts: {state.go_live_attempts}; "
                                      f"cold restart #{state.cold_restarts} did not help; next one in "
                                      f"{max(0, wait_left) // 60} min unless Studio is fixed first.")

                elif state.failed_recoveries >= MAX_RECOVERIES and encoder_locally_healthy():
                    enter_standby('restarts_not_helping',
                                  f"{state.failed_recoveries} recoveries in a row failed; the encoder "
                                  f"is running and producing frames (ingest: {health or 'unknown'}). "
                                  f"Offline for {offline_for}s.")

                else:
                    if state.standby:
                        logger.info(f"Leaving standby ({state.standby}): new evidence "
                                    f"(ingest: {health or 'n/a'}, encoder healthy: {encoder_locally_healthy()})")
                        state.standby = None
                    logger.warning(f"Stream confirmed OFFLINE for {offline_for}s "
                                   f"(ingest: {health or 'n/a'}) - initiating recovery")

                    # Send Discord alert (only once per offline event)
                    if not alerted_offline:
                        alert_credential_error('stream_offline',
                            f"Stream went offline (ingest health: {health or 'unknown'}). "
                            f"Attempting recovery...\n"
                            f"Attempt #{state.attempt + 1}")
                        alerted_offline = True

                    restarted = restart_stream()
                    verify_result = restarted and verify_stream_recovery()
                    if verify_result is True:
                        consecutive_offline = 0
                        state.offline_since = None
                        state.failed_recoveries = 0
                        state.save()

                        # Ensure broadcast is PUBLIC after recovery
                        logger.info("Checking broadcast visibility after recovery...")
                        interruptible_sleep(10)  # Give YouTube a moment
                        ensure_broadcast_public()
                        last_public_check = datetime.now()

                        # Send recovery alert
                        alert_credential_error('stream_recovered',
                            f"Stream successfully recovered!\n"
                            f"Total restarts this session: {state.total_restarts}")
                        alerted_offline = False
                    elif restarted:
                        # The verdict has to be re-established from scratch
                        # before the next attempt - otherwise one failed
                        # recovery rolls straight into the next kill.
                        state.failed_recoveries += 1
                        consecutive_offline = 0
                        state.offline_since = None
                        state.save()
                        logger.warning(f"Recovery #{state.failed_recoveries} did not bring the stream "
                                       f"back - re-evaluating from scratch")
                    else:
                        state.save()
                        logger.info("No restart performed this cycle (see above) - will re-check")

            else:  # status == 'error'
                # Don't restart on errors - could be network issue with status endpoint
                logger.warning("Status check returned error - will retry")
                state.save()

            # Also check FFmpeg progress as secondary health indicator
            # (skip while in fallback mode - the BRB encoder owns the file and
            # transition windows would produce false stall warnings)
            if not is_fallback_mode():
                progress_status = check_ffmpeg_progress()
                if status == 'live' and progress_status is False:
                    logger.warning("FFmpeg progress check failed despite 'live' status - monitoring...")
                if state.standby and get_ffmpeg_pid() is not None and progress_status is False:
                    # The encoder itself is now sick: that IS something a
                    # restart fixes, so the standby no longer applies.
                    logger.warning(f"Encoder stalled while standing by ({state.standby}) - "
                                   f"restarts re-enabled")
                    state.standby = None
                    state.failed_recoveries = 0
                    state.save()

            time.sleep(CHECK_INTERVAL)

        except KeyboardInterrupt:
            logger.info("Watchdog stopped by user")
            break
        except Exception as e:
            logger.error(f"Watchdog error: {e}")
            time.sleep(CHECK_INTERVAL)


if __name__ == '__main__':
    run_watchdog()