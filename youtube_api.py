#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
YouTube Live Data API client — shared by watchdog.py (auto-PUBLIC after
recovery) and admin_api.py (broadcast controls in the WebUI).

Previously this logic lived only inside watchdog.py; it is factored out here so
both consumers share one implementation of token refresh, error classification
and broadcast lookup.

All credentials come from the environment:
    YOUTUBE_CLIENT_ID / YOUTUBE_CLIENT_SECRET / YOUTUBE_REFRESH_TOKEN

Callers may pass on_error(kind, detail) to receive classified failures
('token_expired', 'invalid_credentials', 'insufficient_scope', 'api_error') so
the watchdog can raise its Discord alerts without this module knowing about
Discord.
"""

import os
import json
import time
import threading
from urllib.request import urlopen, Request
from urllib.error import HTTPError
from urllib.parse import urlencode


def _secret(name):
    import secrets_store
    return secrets_store.get(name)


def _vertical_settings():
    try:
        import vertical_stream
        return vertical_stream.load_settings()
    except Exception:
        return None


def _vertical_key():
    """The vertical stream's key while the vertical stream is turned on."""
    vs = _vertical_settings()
    if not vs or not vs.get("enabled"):
        return ""
    return _secret("youtube_vertical_key") or ""

TOKEN_URL = "https://oauth2.googleapis.com/token"
API_BASE = "https://www.googleapis.com/youtube/v3"

PRIVACY_CHOICES = ("public", "unlisted", "private")

# Shared poll cache. The admin API and the watchdog are separate processes
# that both want "what does YouTube think of our stream right now"; without a
# shared cache each one spends quota on its own and the daily 10,000-unit
# allowance runs out. A snapshot younger than SNAPSHOT_MAX_AGE is served from
# this file instead of the API.
SNAPSHOT_FILE = os.path.join(os.getenv("VANTAGECAM_CONFIG_DIR", "/config"), "youtube_snapshot.json")
SNAPSHOT_MAX_AGE = float(os.getenv("YOUTUBE_POLL_SECONDS", "45"))
# While the broadcast is live and YouTube reports a healthy ingest, the poll
# slows down to this (each poll costs about 3-4 units: ~300 an hour at 45 s
# would eat most of the daily allowance on its own). Anything else - not
# live, no data, an error - is polled at SNAPSHOT_MAX_AGE again.
SNAPSHOT_HEALTHY_MAX_AGE = max(SNAPSHOT_MAX_AGE, float(os.getenv("YOUTUBE_POLL_HEALTHY_SECONDS", "120")))

# liveStreams.status.healthStatus.status values that mean "YouTube is
# receiving usable data". 'bad' means data arrives but with problems (bitrate,
# keyframes, audio) - still an ingest that works.
INGEST_RECEIVING = ("good", "ok", "bad")


TITLE_MAX = 100   # YouTube's limit for a title


def clean_title(title):
    """A title YouTube accepts: one line, no angle brackets, at most 100 characters."""
    title = " ".join(str(title or "").replace("<", "").replace(">", "").split())
    return title[:TITLE_MAX].rstrip()


class YouTubeError(Exception):
    """Raised with a human-readable message and a machine-readable kind."""

    def __init__(self, kind, message):
        super().__init__(message)
        self.kind = kind
        self.message = message


class YouTubeClient:
    def __init__(self, client_id=None, client_secret=None, refresh_token=None, on_error=None):
        self.client_id = client_id if client_id is not None else os.getenv("YOUTUBE_CLIENT_ID", "")
        self.client_secret = client_secret if client_secret is not None else _secret("youtube_client_secret")
        self.refresh_token = refresh_token if refresh_token is not None else _secret("youtube_refresh_token")
        self.on_error = on_error
        self._token = None
        self._token_expires = 0.0
        self._lock = threading.Lock()

    # ---- plumbing ---------------------------------------------------------

    @property
    def configured(self):
        return all([self.client_id, self.client_secret, self.refresh_token])

    def _fail(self, kind, message):
        if self.on_error:
            try:
                self.on_error(kind, message)
            except Exception:
                pass
        raise YouTubeError(kind, message)

    @staticmethod
    def _classify(code, body):
        """Map an OAuth/API HTTP error onto a stable kind + readable message."""
        try:
            data = json.loads(body)
        except ValueError:
            data = {}
        desc = (data.get("error_description")
                or data.get("error", {}).get("message") if isinstance(data.get("error"), dict)
                else data.get("error"))
        desc = desc or body[:300]
        if code == 400 and ("invalid_grant" in body or "expired" in body.lower()):
            return "token_expired", ("The YouTube refresh token has expired or been revoked. "
                                     "Regenerate it and update YOUTUBE_REFRESH_TOKEN.")
        if "invalid_client" in body or code == 401:
            return "invalid_credentials", ("YouTube API credentials rejected. Check "
                                           "YOUTUBE_CLIENT_ID and YOUTUBE_CLIENT_SECRET.")
        if code == 403 and ("insufficientPermissions" in body or "SCOPE" in body.upper()):
            return "insufficient_scope", ("The refresh token lacks the youtube scope. Regenerate it "
                                          "with https://www.googleapis.com/auth/youtube.")
        return "api_error", f"YouTube API error {code}: {desc}"

    def _request(self, url, data=None, method="GET", timeout=10):
        token = self.access_token()
        req = Request(url, data=data, method=method)
        req.add_header("Authorization", f"Bearer {token}")
        if data is not None:
            req.add_header("Content-Type", "application/json")
        try:
            with urlopen(req, timeout=timeout) as resp:
                raw = resp.read().decode()
                return json.loads(raw) if raw.strip() else {}   # DELETE answers with no body
        except HTTPError as e:
            kind, msg = self._classify(e.code, e.read().decode(errors="replace"))
            self._fail(kind, msg)
        except Exception as e:
            self._fail("api_error", f"YouTube API request failed: {e}")

    def access_token(self):
        """Cached access token; refreshed ~1 minute before it expires."""
        if not self.configured:
            self._fail("not_configured",
                       "YouTube API is not configured (set YOUTUBE_CLIENT_ID, "
                       "YOUTUBE_CLIENT_SECRET and YOUTUBE_REFRESH_TOKEN).")
        with self._lock:
            if self._token and time.time() < self._token_expires:
                return self._token
            payload = urlencode({
                "client_id": self.client_id,
                "client_secret": self.client_secret,
                "refresh_token": self.refresh_token,
                "grant_type": "refresh_token",
            }).encode()
            req = Request(TOKEN_URL, data=payload, method="POST")
            req.add_header("Content-Type", "application/x-www-form-urlencoded")
            try:
                with urlopen(req, timeout=10) as resp:
                    result = json.loads(resp.read().decode())
            except HTTPError as e:
                kind, msg = self._classify(e.code, e.read().decode(errors="replace"))
                self._fail(kind, msg)
            except Exception as e:
                self._fail("api_error", f"Could not reach the YouTube token endpoint: {e}")
            self._token = result.get("access_token")
            self._token_expires = time.time() + max(60, int(result.get("expires_in", 3600))) - 60
            if not self._token:
                self._fail("api_error", "Token endpoint returned no access_token")
            return self._token

    # ---- broadcasts -------------------------------------------------------

    def get_active_broadcast(self, stream_key=None):
        """The broadcast currently on air, or the next upcoming one.

        Returns None when the channel has neither. Privacy can be changed on
        an upcoming broadcast too, which is why both are considered.
        """
        return self.get_active_broadcasts(stream_key)[0]

    def get_active_broadcasts(self, stream_key=None):
        """(main, live): main as get_active_broadcast(); live = every broadcast
        on air (the 16:9 one plus, with the vertical stream on, the 9:16 one).

        With more than one broadcast around, main is the one bound to the main
        stream key's stream (STREAM_KEY or the youtube_key secret), and never
        the one bound to the vertical key's stream, so the broadcast controls
        never pick up the vertical broadcast by accident.
        """
        main, live, _vertical = self.get_broadcasts(stream_key)
        return main, live

    def get_broadcasts(self, stream_key=None, vertical_key=None, healths=None):
        """(main, live, vertical): the main broadcast (on air, else upcoming),
        every broadcast on air, and the broadcast bound to the vertical stream
        key's stream (on air or upcoming; None when there is no vertical key).
        healths: {key: get_stream_health()} already fetched, to save a call."""
        key = stream_key if stream_key is not None else _secret("youtube_key")
        if vertical_key is None:
            vertical_key = _vertical_key()
        lists = {}

        def fetch(status):
            if status not in lists:
                params = urlencode({"part": "id,status,snippet,contentDetails",
                                    "broadcastStatus": status, "broadcastType": "all"})
                result = self._request(f"{API_BASE}/liveBroadcasts?{params}")
                lists[status] = [self._broadcast_record(b, status) for b in (result.get("items") or [])]
            return lists[status]

        active = fetch("active")
        ids = {}
        need_ids = len(active) > 1 or bool(vertical_key)
        if need_ids:
            wanted = [k for k in (key, vertical_key) if k]
            if healths is None:
                try:
                    healths = self.get_streams_health(wanted)
                except YouTubeError:
                    healths = {}
            ids = {k: ((healths or {}).get(k) or {}).get("id") for k in wanted}
        main_sid = ids.get(key) if key else None
        vert_sid = ids.get(vertical_key) if vertical_key else None

        def pick(items):
            """Bound to the main stream; else the first one not bound to the
            vertical stream (an unknown stream id keeps the old first-one rule)."""
            if not items:
                return None
            for b in items:
                if main_sid and b.get("bound_stream_id") == main_sid:
                    return b
            for b in items:
                if not vert_sid or b.get("bound_stream_id") != vert_sid:
                    return b
            return None

        main = pick(active)
        if main is None:
            main = pick(fetch("upcoming"))
        vertical = None
        if vertical_key and vert_sid:
            for status in ("active", "upcoming"):
                vertical = next((b for b in fetch(status) if b.get("bound_stream_id") == vert_sid), None)
                if vertical:
                    break
        return main, active, vertical

    @staticmethod
    def _broadcast_record(b, state):
        cd = b.get("contentDetails", {}) or {}
        sn = b.get("snippet", {}) or {}
        monitor = (cd.get("monitorStream") or {}).get("enableMonitorStream")
        thumbs = sn.get("thumbnails") or {}
        thumb = None
        for size in ("maxres", "standard", "high", "medium", "default"):
            if thumbs.get(size, {}).get("url"):
                thumb = thumbs[size]["url"]
                break
        return {
            "id": b["id"],
            "title": sn.get("title", ""),
            "description": sn.get("description", ""),
            "privacy": b.get("status", {}).get("privacyStatus", ""),
            "lifecycle": b.get("status", {}).get("lifeCycleStatus", ""),
            "state": state,
            "watch_url": f"https://www.youtube.com/watch?v={b['id']}",
            "scheduled_start": sn.get("scheduledStartTime"),
            "actual_start": sn.get("actualStartTime"),
            "actual_end": sn.get("actualEndTime"),
            "thumbnail": thumb,
            # What "Go Live" needs to know: which stream feeds it, whether a
            # monitor (testing) stage sits before live, and the auto flags.
            "bound_stream_id": cd.get("boundStreamId"),
            "monitor_stream": bool(monitor) if monitor is not None else None,
            "auto_start": cd.get("enableAutoStart"),
            "auto_stop": cd.get("enableAutoStop"),
            "dvr": cd.get("enableDvr"),
            "latency": cd.get("latencyPreference"),
            "live_chat_id": sn.get("liveChatId"),
        }

    def list_broadcasts(self, status, max_results=5):
        """Broadcasts in one broadcastStatus bucket (active|upcoming|completed),
        newest first as YouTube returns them."""
        params = urlencode({"part": "id,status,snippet,contentDetails",
                            "broadcastStatus": status, "broadcastType": "all",
                            "maxResults": max_results})
        result = self._request(f"{API_BASE}/liveBroadcasts?{params}")
        return [self._broadcast_record(b, status) for b in (result.get("items") or [])]

    def insert_broadcast(self, title, description="", privacy="public",
                         auto_start=True, auto_stop=True, dvr=None, latency=None):
        """Create a broadcast ready to go live now (50 quota units). Monitor
        stream is disabled so 'live' is one transition away."""
        from datetime import datetime, timezone
        if privacy not in PRIVACY_CHOICES:
            privacy = "public"
        content = {"enableAutoStart": bool(auto_start), "enableAutoStop": bool(auto_stop),
                   "monitorStream": {"enableMonitorStream": False}}
        if dvr is not None:
            content["enableDvr"] = bool(dvr)
        if latency in ("normal", "low", "ultraLow"):
            content["latencyPreference"] = latency
        body = json.dumps({
            "snippet": {"title": title[:100],
                        "description": description[:5000],
                        "scheduledStartTime": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")},
            "status": {"privacyStatus": privacy, "selfDeclaredMadeForKids": False},
            "contentDetails": content,
        }).encode()
        result = self._request(f"{API_BASE}/liveBroadcasts?{urlencode({'part': 'snippet,status,contentDetails'})}",
                               data=body, method="POST", timeout=20)
        return self._broadcast_record(result, "upcoming")

    def bind_broadcast(self, broadcast_id, stream_id):
        """Attach a stream to a broadcast (50 quota units) - what the key
        dropdown in Studio does."""
        params = urlencode({"id": broadcast_id, "streamId": stream_id, "part": "id,status,snippet,contentDetails"})
        result = self._request(f"{API_BASE}/liveBroadcasts/bind?{params}", data=b"", method="POST", timeout=20)
        return self._broadcast_record(result, "upcoming")

    def delete_broadcast(self, broadcast_id):
        """liveBroadcasts.delete (1 quota unit): remove a broadcast that never
        went on air. Not for a live or finished one - that deletes the video."""
        self._request(f"{API_BASE}/liveBroadcasts?{urlencode({'id': broadcast_id})}",
                      method="DELETE", timeout=20)

    # What videos.update resets to its default when a part is sent without it
    _VIDEO_SNIPPET_KEYS = ("categoryId", "tags", "defaultLanguage", "defaultAudioLanguage")
    _VIDEO_STATUS_KEYS = ("embeddable", "license", "publicStatsViewable",
                          "selfDeclaredMadeForKids", "containsSyntheticMedia")

    def copy_video_details(self, from_id, to_id):
        """Give one broadcast's video the category, tags, language and the
        embedding / made-for-kids / licence choices of another (videos.list 1
        unit, videos.update 50 units, and only when something differs).
        Title, description and visibility of the target are kept.
        Returns the names of what was copied."""
        params = urlencode({"part": "snippet,status", "id": f"{from_id},{to_id}"})
        items = {v.get("id"): v for v in (self._request(f"{API_BASE}/videos?{params}").get("items") or [])}
        src, dst = items.get(from_id), items.get(to_id)
        if not src or not dst:
            return []
        s_sn, d_sn = src.get("snippet", {}) or {}, dst.get("snippet", {}) or {}
        s_st, d_st = src.get("status", {}) or {}, dst.get("status", {}) or {}
        copied = [k for k in self._VIDEO_SNIPPET_KEYS if k in s_sn and s_sn.get(k) != d_sn.get(k)]
        status_diff = [k for k in self._VIDEO_STATUS_KEYS if k in s_st and s_st.get(k) != d_st.get(k)]
        body, parts = {"id": to_id}, []
        if copied:
            snippet = {"title": d_sn.get("title", ""), "description": d_sn.get("description", ""),
                       "categoryId": d_sn.get("categoryId")}
            for k in self._VIDEO_SNIPPET_KEYS:
                value = s_sn.get(k, d_sn.get(k))
                if value is not None:
                    snippet[k] = value
            body["snippet"] = snippet
            parts.append("snippet")
        if status_diff:
            status = {"privacyStatus": d_st.get("privacyStatus")}
            for k in self._VIDEO_STATUS_KEYS:
                value = s_st.get(k, d_st.get(k))
                if value is not None:
                    status[k] = value
            body["status"] = status
            parts.append("status")
        if not parts:
            return []
        self._request(f"{API_BASE}/videos?{urlencode({'part': ','.join(parts)})}",
                      data=json.dumps(body).encode(), method="PUT", timeout=20)
        names = {"categoryId": "category", "defaultLanguage": "language",
                 "defaultAudioLanguage": "audio language", "selfDeclaredMadeForKids": "made-for-kids choice",
                 "publicStatsViewable": "public stats choice", "containsSyntheticMedia": "altered-content choice",
                 "embeddable": "embedding", "license": "licence"}
        return [names.get(k, k) for k in copied + status_diff]

    def set_thumbnail(self, video_id, image_bytes, content_type="image/jpeg"):
        """thumbnails.set (50 quota units). Best effort - channels without
        custom-thumbnail eligibility are refused by YouTube."""
        token = self.access_token()
        url = f"https://www.googleapis.com/upload/youtube/v3/thumbnails/set?{urlencode({'videoId': video_id})}"
        req = Request(url, data=image_bytes, method="POST")
        req.add_header("Authorization", f"Bearer {token}")
        req.add_header("Content-Type", content_type)
        try:
            with urlopen(req, timeout=30) as resp:
                return json.loads(resp.read().decode())
        except HTTPError as e:
            kind, msg = self._classify(e.code, e.read().decode(errors="replace"))
            self._fail(kind, msg)
        except Exception as e:
            self._fail("api_error", f"thumbnail upload failed: {e}")

    def copy_thumbnail(self, from_url, to_video_id):
        """Fetch a broadcast's thumbnail image and set it on another."""
        req = Request(from_url, headers={"User-Agent": "VantageCam"})
        with urlopen(req, timeout=20) as resp:
            data = resp.read()
            ctype = resp.headers.get("Content-Type", "image/jpeg").split(";")[0] or "image/jpeg"
        if not data or len(data) > 2 * 1024 * 1024:
            self._fail("api_error", "thumbnail image missing or over 2MB")
        return self.set_thumbnail(to_video_id, data, ctype)

    def list_streams(self):
        """Every stream on the channel with its key masked (for diagnostics)."""
        params = urlencode({"part": "id,snippet,cdn,status", "mine": "true", "maxResults": 50})
        result = self._request(f"{API_BASE}/liveStreams?{params}")
        out = []
        for item in result.get("items") or []:
            cdn = item.get("cdn", {}) or {}
            name = (cdn.get("ingestionInfo", {}) or {}).get("streamName", "") or ""
            status = item.get("status", {}) or {}
            health = status.get("healthStatus", {}) or {}
            out.append({
                "id": item.get("id"),
                "title": item.get("snippet", {}).get("title", ""),
                "key_masked": (name[:4] + "…" + name[-4:]) if len(name) > 8 else "…",
                "key": name,
                "resolution": cdn.get("resolution"), "frame_rate": cdn.get("frameRate"),
                "ingestion_type": cdn.get("ingestionType"),
                "stream_status": status.get("streamStatus"),
                "health": health.get("status"),
                "is_default": item.get("snippet", {}).get("isDefaultStream"),
                "reasons": [((cs.get("reason") or cs.get("description") or "")[:160])
                            for cs in (health.get("configurationIssues") or [])][:5],
            })
        return out

    def get_broadcast(self, broadcast_id):
        """Fresh lifecycle/privacy for one broadcast, or None if it is gone."""
        params = urlencode({"part": "id,status,snippet,contentDetails", "id": broadcast_id})
        result = self._request(f"{API_BASE}/liveBroadcasts?{params}")
        items = result.get("items") or []
        if not items:
            return None
        lifecycle = items[0].get("status", {}).get("lifeCycleStatus", "")
        state = "active" if lifecycle in ("live", "liveStarting", "testing", "testStarting") else "upcoming"
        return self._broadcast_record(items[0], state)

    def transition(self, broadcast_id, status):
        """liveBroadcasts.transition - the API form of Studio's Go Live button
        ('live'), the monitor stage ('testing') or ending ('complete').
        Returns the lifecycle YouTube reports afterwards. A 'redundant
        transition' (already in that state) is treated as success."""
        if status not in ("testing", "live", "complete"):
            self._fail("bad_request", f"unknown transition {status}")
        params = urlencode({"broadcastStatus": status, "id": broadcast_id, "part": "status"})
        try:
            result = self._request(f"{API_BASE}/liveBroadcasts/transition?{params}",
                                   data=b"", method="POST", timeout=20)
        except YouTubeError as e:
            if "redundantTransition" in e.message or "redundant" in e.message.lower():
                return status
            raise
        return result.get("status", {}).get("lifeCycleStatus", "")

    def set_privacy(self, broadcast_id, privacy):
        """Set a broadcast's visibility. Only the status part is sent, so
        snippet fields on a live broadcast are never disturbed."""
        if privacy not in PRIVACY_CHOICES:
            self._fail("bad_request", f"privacy must be one of {', '.join(PRIVACY_CHOICES)}")
        body = json.dumps({"id": broadcast_id, "status": {"privacyStatus": privacy}}).encode()
        result = self._request(f"{API_BASE}/liveBroadcasts?{urlencode({'part': 'status'})}",
                               data=body, method="PUT")
        return result.get("status", {}).get("privacyStatus")

    def _set_content_flag(self, broadcast_id, name, enabled):
        """Change one on/off setting of a broadcast. The rest of its settings
        are read first and sent back as they are (liveBroadcasts.list +
        update, 1 unit each). Returns True when something was changed."""
        params = urlencode({"part": "id,contentDetails", "id": broadcast_id})
        items = (self._request(f"{API_BASE}/liveBroadcasts?{params}") or {}).get("items") or []
        if not items:
            return False
        details = dict(items[0].get("contentDetails") or {})
        if details.get(name) is bool(enabled):
            return False
        details[name] = bool(enabled)
        for read_only in ("boundStreamId", "boundStreamLastUpdateTimeMs"):
            details.pop(read_only, None)
        body = json.dumps({"id": broadcast_id, "contentDetails": details}).encode()
        self._request(f"{API_BASE}/liveBroadcasts?{urlencode({'part': 'contentDetails'})}",
                      data=body, method="PUT", timeout=20)
        return True

    def set_auto_stop(self, broadcast_id, enabled):
        """Change only "end the broadcast when the stream stops" (auto-stop)."""
        return self._set_content_flag(broadcast_id, "enableAutoStop", enabled)

    def set_auto_start(self, broadcast_id, enabled):
        """Change only "start the broadcast when the stream connects"
        (auto-start). YouTube acts on it at the moment a stream key connects,
        not for a key that is already sending."""
        return self._set_content_flag(broadcast_id, "enableAutoStart", enabled)

    def set_title(self, broadcast_id, title, expect=None):
        """Change a broadcast's title (liveBroadcasts.list + update, 1 quota
        unit each). The description and start time are sent back unchanged,
        because the snippet part replaces all of them.

        expect: titles the broadcast may have now. When it has another one
        (somebody edited it by hand) nothing is written.
        Returns {"changed", "current", "previous"}; current is None when the
        broadcast no longer exists."""
        title = clean_title(title)
        if not title:
            self._fail("bad_request", "the title is empty")
        params = urlencode({"part": "id,snippet", "id": broadcast_id})
        items = (self._request(f"{API_BASE}/liveBroadcasts?{params}") or {}).get("items") or []
        if not items:
            return {"changed": False, "current": None, "previous": None}
        sn = items[0].get("snippet", {}) or {}
        current = sn.get("title", "")
        if current == title or (expect is not None and current not in expect):
            return {"changed": False, "current": current, "previous": current}
        snippet = {"title": title, "description": sn.get("description", ""),
                   "scheduledStartTime": sn.get("scheduledStartTime")}
        if sn.get("scheduledEndTime"):
            snippet["scheduledEndTime"] = sn["scheduledEndTime"]
        body = json.dumps({"id": broadcast_id, "snippet": snippet}).encode()
        result = self._request(f"{API_BASE}/liveBroadcasts?{urlencode({'part': 'snippet'})}",
                               data=body, method="PUT", timeout=20)
        applied = ((result or {}).get("snippet", {}) or {}).get("title", title)
        return {"changed": True, "current": applied, "previous": current}

    # ---- live chat (Lake Facts chat game) ----------------------------------

    def list_chat_messages(self, chat_id, page_token=None, max_results=2000):
        """liveChatMessages.list (5 quota units). With a page token: everything
        since that token was issued. Returns the raw response (items,
        nextPageToken)."""
        params = {"liveChatId": chat_id, "part": "snippet,authorDetails",
                  "maxResults": max_results}
        if page_token:
            params["pageToken"] = page_token
        return self._request(f"{API_BASE}/liveChat/messages?{urlencode(params)}") or {}

    def send_chat_message(self, chat_id, text):
        """liveChatMessages.insert (50 quota units) as the channel owner."""
        body = json.dumps({"snippet": {
            "liveChatId": chat_id, "type": "textMessageEvent",
            "textMessageDetails": {"messageText": text[:200]}}}).encode()
        return self._request(f"{API_BASE}/liveChat/messages?part=snippet", data=body, method="POST")

    def get_viewers(self, video_id):
        """Concurrent viewers, or None when YouTube is not reporting them
        (it omits the field when the broadcast is not live)."""
        params = urlencode({"part": "liveStreamingDetails", "id": video_id})
        result = self._request(f"{API_BASE}/videos?{params}")
        items = result.get("items") or []
        if not items:
            return None
        details = items[0].get("liveStreamingDetails", {})
        viewers = details.get("concurrentViewers")
        try:
            return int(viewers) if viewers is not None else None
        except (TypeError, ValueError):
            return None

    def get_viewers_many(self, video_ids):
        """{video_id: concurrent viewers or None} for up to 50 videos in one
        call (1 unit)."""
        ids = [v for v in video_ids if v][:50]
        out = {v: None for v in ids}
        if not ids:
            return out
        params = urlencode({"part": "liveStreamingDetails", "id": ",".join(ids)})
        result = self._request(f"{API_BASE}/videos?{params}")
        for item in result.get("items") or []:
            viewers = (item.get("liveStreamingDetails") or {}).get("concurrentViewers")
            try:
                out[item.get("id")] = int(viewers) if viewers is not None else None
            except (TypeError, ValueError):
                pass
        return out

    # ---- ingest (liveStreams) -----------------------------------------------

    def get_stream_health(self, stream_key):
        """YouTube's own verdict on the ingest behind STREAM_KEY.

        This is the signal an encoder should trust: it says whether YouTube
        is *receiving* our data, independently of whether a broadcast has
        been bound to the stream or auto-started. Returns None when the key
        does not belong to this channel (or is empty), else:
            {"id", "title", "stream_status", "health", "reasons": [..]}
        stream_status: active | inactive | ready | created | error
        health:        good | ok | bad | noData   (None when YouTube omits it)
        """
        if not stream_key:
            return None
        return self.get_streams_health([stream_key]).get(stream_key)

    def get_streams_health(self, stream_keys):
        """{key: health as get_stream_health() or None} for several keys in one
        liveStreams call (1 unit)."""
        keys = [k for k in stream_keys if k]
        out = {k: None for k in keys}
        if not keys:
            return out
        params = urlencode({"part": "id,snippet,cdn,status", "mine": "true", "maxResults": 50})
        result = self._request(f"{API_BASE}/liveStreams?{params}")
        for item in result.get("items") or []:
            name = (item.get("cdn", {}).get("ingestionInfo", {}) or {}).get("streamName", "")
            if name not in out or out[name] is not None:
                continue
            status = item.get("status", {}) or {}
            health = status.get("healthStatus", {}) or {}
            reasons = []
            for cs in health.get("configurationIssues") or []:
                reason = cs.get("reason") or cs.get("description") or ""
                if reason and reason not in reasons:
                    reasons.append(reason[:160])
            out[name] = {
                "id": item.get("id"),
                "title": item.get("snippet", {}).get("title", ""),
                "stream_status": status.get("streamStatus"),
                "health": health.get("status"),
                "reasons": reasons[:5],
            }
        return out


def _read_snapshot():
    try:
        with open(SNAPSHOT_FILE) as f:
            data = json.load(f)
        if isinstance(data, dict) and "at" in data:
            return data
    except (OSError, ValueError):
        pass
    return None


def _write_snapshot(data):
    tmp = SNAPSHOT_FILE + ".tmp"
    try:
        with open(tmp, "w") as f:
            json.dump(data, f)
        os.replace(tmp, SNAPSHOT_FILE)
    except OSError:
        pass


def invalidate_snapshot():
    """Force the next snapshot() to query YouTube (after a privacy change etc.)."""
    try:
        os.remove(SNAPSHOT_FILE)
    except OSError:
        pass


def snapshot_healthy(snap):
    """Live on YouTube with a healthy ingest: nothing to watch closely."""
    if not snap or not snap.get("available"):
        return False
    b = snap.get("broadcast") or {}
    ingest = snap.get("ingest") or {}
    return (b.get("state") == "active" and b.get("lifecycle") == "live"
            and ingest.get("health") in ("good", "ok"))


def snapshot(stream_key=None, max_age=None, on_error=None):
    """One combined poll - broadcast + viewers + ingest health - shared by every
    process through SNAPSHOT_FILE.

    Returns a dict that never raises:
        {"at": epoch, "configured": bool, "available": bool,
         "broadcast": {...} | None, "ingest": {...} | None,
         "kind": str, "note": str}
    'available' is False when the API could not be reached; 'note' says why.
    """
    cached = _read_snapshot()
    if max_age is None:
        max_age = SNAPSHOT_HEALTHY_MAX_AGE if snapshot_healthy(cached) else SNAPSHOT_MAX_AGE
    if cached and max_age > 0 and time.time() - cached["at"] < max_age:
        return cached

    yt = client(on_error=on_error)
    data = {"at": time.time(), "configured": yt.configured, "available": False,
            "broadcast": None, "ingest": None, "kind": "", "note": ""}
    if not yt.configured:
        data["note"] = ("Set YOUTUBE_CLIENT_ID, YOUTUBE_CLIENT_SECRET and "
                        "YOUTUBE_REFRESH_TOKEN to control the broadcast from here.")
        return data
    vertical_key = _vertical_key()
    main_key = stream_key or ""
    healths = None
    try:
        # One liveStreams call covers both keys (ingest health + which
        # broadcast is bound to which stream)
        if main_key or vertical_key:
            try:
                healths = yt.get_streams_health([main_key or _secret("youtube_key"), vertical_key])
            except YouTubeError as e:
                healths = {}
                data["ingest_note"] = e.message
        broadcast, live, vertical = yt.get_broadcasts(main_key or None, vertical_key, healths)
        # Viewer counts of every broadcast on air in one videos call (1 unit)
        on_air = [b for b in (broadcast, vertical) if b is not None and b.get("state") == "active"]
        if len(live) > 1:
            on_air += live
        ids = list(dict.fromkeys(b["id"] for b in on_air))
        try:
            counts = yt.get_viewers_many(ids) if ids else {}
        except YouTubeError:
            counts = {}
        for b in [x for x in (broadcast, vertical) if x is not None] + list(live):
            b["viewers"] = counts.get(b["id"])
        data["broadcast"] = broadcast
        # Every broadcast on air (chat game: the vertical broadcast's chat too)
        data["live_broadcasts"] = []
        for b in live:
            if broadcast is not None and b["id"] == broadcast["id"]:
                b = broadcast
            elif vertical is not None and b["id"] == vertical["id"]:
                b = vertical
            data["live_broadcasts"].append({k: b.get(k) for k in (
                "id", "title", "live_chat_id", "viewers", "watch_url", "bound_stream_id")})
        if broadcast is None:
            data["note"] = "No active or upcoming broadcast on this channel."
        if vertical_key:
            v_ingest = (healths or {}).get(vertical_key)
            data["vertical"] = {
                "broadcast": vertical, "ingest": v_ingest,
                "note": ("" if vertical else
                         "No broadcast is bound to the vertical stream key yet." if v_ingest else
                         "The vertical stream key was not found on this channel."),
            }
        data["available"] = True
    except YouTubeError as e:
        data.update(kind=e.kind, note=e.message)
        _write_snapshot(data)
        return data
    # Ingest health is best-effort: a channel whose key is not in the list
    # (or a transient error) must not hide the broadcast information.
    if main_key and healths is not None:
        data["ingest"] = healths.get(main_key)
        if data["ingest"] is None and "ingest_note" not in data:
            data["ingest_note"] = "The configured stream key was not found on this channel."
    sync_vertical_privacy(yt, data)
    _write_snapshot(data)
    return data


# Last privacy the vertical sync asked for, per broadcast: never repeat a
# failing change more than every SYNC_RETRY_SECONDS (each call is 50 units).
SYNC_RETRY_SECONDS = 600
_sync_tried = {}


def sync_vertical_privacy(yt, data, now=None):
    """'Vertical follows the primary's visibility' (vertical_stream setting
    follow_privacy, on by default): whenever a fresh poll sees the two
    broadcasts with different visibility, set the vertical one to match.
    Covers a vertical broadcast YouTube created unlisted, and every change
    made to the primary (WebUI, automatic outage visibility, YouTube Studio).
    Returns the visibility applied, or None."""
    vs = _vertical_settings()
    if not vs or not vs.get("enabled") or not vs.get("follow_privacy", True):
        return None
    main = data.get("broadcast")
    vert = (data.get("vertical") or {}).get("broadcast")
    if not main or not vert or main["id"] == vert["id"]:
        return None
    want = main.get("privacy")
    if want not in PRIVACY_CHOICES or vert.get("privacy") == want:
        return None
    now = now if now is not None else time.time()
    tried = _sync_tried.get(vert["id"])
    if tried and tried[0] == want and now - tried[1] < SYNC_RETRY_SECONDS:
        return None
    _sync_tried[vert["id"]] = (want, now)
    try:
        applied = yt.set_privacy(vert["id"], want)
    except YouTubeError as e:
        data["vertical"]["sync_note"] = f"Could not match the primary's visibility: {e.message}"
        return None
    vert["privacy"] = applied
    try:
        import events
        events.record("visibility", f"Vertical broadcast visibility set to {applied} to match the primary", "info")
    except Exception:
        pass
    return applied


GO_LIVE_LIFECYCLES = ("ready", "created", "testing", "testStarting")


def go_live_assessment(broadcast, ingest):
    """Can the watchdog press Go Live on this broadcast with this ingest?

    Returns (verdict, reason) where verdict is one of:
        'go_live'      - transition it now
        'rebind'       - the broadcast is bound to another stream; bind ours first
        'starting'     - YouTube is already starting it; hands off
        'no_broadcast' - nothing to transition (create one or cold-restart)
        'no_ingest'    - YouTube is not receiving our stream
        'wrong_state'  - the broadcast is in a state Go Live does not apply to
    Shared by the watchdog (decision) and the diagnostics page (explanation),
    so what the operator reads is exactly what the watchdog does.
    """
    ingest = ingest or {}
    receiving = ingest.get("health") in INGEST_RECEIVING or ingest.get("stream_status") == "active"
    if not receiving:
        return "no_ingest", (f"YouTube reports our stream as {ingest.get('stream_status') or 'unknown'}/"
                             f"{ingest.get('health') or 'no health'} - nothing to go live with")
    if not broadcast:
        return "no_broadcast", "YouTube has no active or upcoming broadcast on this channel"
    lc = broadcast.get("lifecycle")
    if broadcast.get("state") == "active" or lc in ("live", "liveStarting"):
        return "starting" if lc == "liveStarting" else "wrong_state", f"broadcast is already {lc}"
    if lc not in GO_LIVE_LIFECYCLES:
        return "wrong_state", f"broadcast '{broadcast.get('title', '')}' is {lc}, which Go Live does not apply to"
    bound = broadcast.get("bound_stream_id")
    ours = ingest.get("id")
    if bound and ours and bound != ours:
        return "rebind", (f"broadcast '{broadcast.get('title', '')}' is bound to stream {bound}, "
                          f"not to ours ({ours})")
    return "go_live", (f"broadcast '{broadcast.get('title', '')}' is {lc} and bound to our stream; "
                       f"ingest {ingest.get('stream_status')}/{ingest.get('health')}")


def diagnostics(stream_key=None, on_error=None):
    """Everything YouTube knows about this channel's live setup, plus the
    watchdog's verdict on it. 4 quota units. Never raises."""
    out = {"at": time.time(), "configured": False, "available": False, "note": "",
           "streams": [], "our_stream": None, "active": [], "upcoming": [], "completed": [],
           "verdict": None, "reason": ""}
    yt = client(on_error=on_error)
    out["configured"] = yt.configured
    if not yt.configured:
        out["note"] = "YouTube API credentials are not set."
        return out
    try:
        streams = yt.list_streams()
        for st in streams:
            if stream_key and st.pop("key", None) == stream_key:
                st["is_ours"] = True
                out["our_stream"] = st
            else:
                st.pop("key", None)
                st["is_ours"] = False
        out["streams"] = streams
        out["active"] = yt.list_broadcasts("active", 3)
        out["upcoming"] = yt.list_broadcasts("upcoming", 5)
        out["completed"] = yt.list_broadcasts("completed", 3)
        out["available"] = True
    except YouTubeError as e:
        out["note"] = e.message
        return out
    if stream_key and out["our_stream"] is None:
        out["note"] = "The configured stream key does not belong to any stream on this channel."
    current = (out["active"] or out["upcoming"] or [None])[0]
    verdict, reason = go_live_assessment(current, out["our_stream"] or {})
    if current and current.get("state") == "active" and current.get("lifecycle") == "live":
        verdict, reason = "live", f"'{current.get('title', '')}' is live"
    out["verdict"], out["reason"] = verdict, reason
    return out


_default_client = None
_default_lock = threading.Lock()


def client(on_error=None):
    """Process-wide client so the access token is refreshed once, not per call."""
    global _default_client
    with _default_lock:
        if _default_client is None:
            _default_client = YouTubeClient(on_error=on_error)
        elif on_error is not None:
            _default_client.on_error = on_error
        return _default_client


if __name__ == "__main__":
    import sys
    key = _secret("youtube_key")
    if len(sys.argv) > 1 and sys.argv[1] == "diag":
        print(json.dumps(diagnostics(stream_key=key), indent=2))
    else:
        print(json.dumps(snapshot(stream_key=key, max_age=0), indent=2))
