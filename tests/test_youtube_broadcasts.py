"""youtube_api: primary vs vertical broadcast, visibility sync."""
import os
import sys
import json
import shutil
import tempfile
import importlib
import unittest
from urllib.parse import urlparse, parse_qs

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))


def bc(bid, stream, privacy="public"):
    return {"id": bid, "status": {"privacyStatus": privacy, "lifeCycleStatus": "live"},
            "snippet": {"title": bid, "liveChatId": "chat-" + bid},
            "contentDetails": {"boundStreamId": stream}}


def stream(sid, key, health="good"):
    return {"id": sid, "snippet": {"title": sid},
            "cdn": {"ingestionInfo": {"streamName": key}},
            "status": {"streamStatus": "active", "healthStatus": {"status": health}}}


class YouTubeBroadcastsTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.env_backup = dict(os.environ)
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        os.environ["VANTAGECAM_SECRETS_FILE"] = os.path.join(self.dir, "secrets.json")
        os.environ["VANTAGECAM_DOCKER_SECRETS_DIR"] = os.path.join(self.dir, "rs")
        for env in ("YOUTUBE_KEY", "YOUTUBE_VERTICAL_KEY"):
            os.environ.pop(env, None)
        import secrets_store, vertical_stream, youtube_api
        self.S = importlib.reload(secrets_store)
        self.V = importlib.reload(vertical_stream)
        self.Y = importlib.reload(youtube_api)
        self.S.set_secret("youtube_key", "main-key")
        self.S.set_secret("youtube_vertical_key", "vert-key")
        self.active, self.upcoming = [], []
        self.streams = [stream("s-main", "main-key"), stream("s-vert", "vert-key")]
        self.puts = []
        self.calls = []
        test = self

        class Fake(self.Y.YouTubeClient):
            def _request(self, url, data=None, method="GET", timeout=10):
                u = urlparse(url)
                q = parse_qs(u.query)
                test.calls.append(u.path.rsplit("/", 1)[-1])
                if u.path.endswith("/liveBroadcasts") and method == "PUT":
                    body = json.loads(data)
                    test.puts.append((body["id"], body["status"]["privacyStatus"]))
                    return {"status": body["status"]}
                if u.path.endswith("/liveBroadcasts"):
                    return {"items": test.active if q["broadcastStatus"][0] == "active" else test.upcoming}
                if u.path.endswith("/liveStreams"):
                    return {"items": test.streams}
                if u.path.endswith("/videos"):
                    ids = q["id"][0].split(",")
                    return {"items": [{"id": v, "liveStreamingDetails": {"concurrentViewers": str(3 + i)}}
                                      for i, v in enumerate(ids)]}
                raise AssertionError(url)
        self.yt = Fake("id", "secret", "token")

    def tearDown(self):
        os.environ.clear()
        os.environ.update(self.env_backup)
        shutil.rmtree(self.dir)

    def test_primary_is_never_the_vertical_broadcast(self):
        # YouTube lists the vertical broadcast first
        self.active = [bc("tall", "s-vert"), bc("wide", "s-main")]
        main, live, vert = self.yt.get_broadcasts(None, "vert-key")
        self.assertEqual((main["id"], vert["id"], len(live)), ("wide", "tall", 2))
        # only the vertical one is live: it is not the primary
        self.active = [bc("tall", "s-vert")]
        self.upcoming = [bc("next", "s-main", "unlisted")]
        main, live, vert = self.yt.get_broadcasts(None, "vert-key")
        self.assertEqual((main["id"], main["state"], vert["id"]), ("next", "upcoming", "tall"))

    def test_vertical_found_while_upcoming(self):
        self.active = [bc("wide", "s-main")]
        self.upcoming = [bc("tall", "s-vert", "unlisted")]
        _main, _live, vert = self.yt.get_broadcasts(None, "vert-key")
        self.assertEqual((vert["id"], vert["state"]), ("tall", "upcoming"))

    def test_snapshot_reports_both_and_vertical_follows_visibility(self):
        self.V.save_settings({"enabled": True})
        self.Y._default_client = self.yt
        self.active = [bc("wide", "s-main", "public"), bc("tall", "s-vert", "unlisted")]
        snap = self.Y.snapshot(stream_key="main-key", max_age=0)
        self.assertEqual(snap["broadcast"]["id"], "wide")
        self.assertEqual(snap["vertical"]["broadcast"]["id"], "tall")
        self.assertEqual(snap["vertical"]["ingest"]["health"], "good")
        self.assertEqual(snap["ingest"]["id"], "s-main")
        self.assertEqual(self.puts, [("tall", "public")])
        self.assertEqual(snap["vertical"]["broadcast"]["privacy"], "public")
        # a failing/rejected change is not retried on every poll
        self.puts.clear()
        self.active[1]["status"]["privacyStatus"] = "unlisted"
        self.Y.snapshot(stream_key="main-key", max_age=0)
        self.assertEqual(self.puts, [])

    def test_follow_off_leaves_the_vertical_alone(self):
        self.V.save_settings({"enabled": True, "follow_privacy": False})
        self.Y._default_client = self.yt
        self.active = [bc("wide", "s-main", "public"), bc("tall", "s-vert", "unlisted")]
        snap = self.Y.snapshot(stream_key="main-key", max_age=0)
        self.assertEqual(self.puts, [])
        self.assertEqual(snap["vertical"]["broadcast"]["privacy"], "unlisted")

    def test_no_vertical_section_while_off(self):
        self.Y._default_client = self.yt
        self.active = [bc("wide", "s-main")]
        snap = self.Y.snapshot(stream_key="main-key", max_age=0)
        self.assertNotIn("vertical", snap)

    def test_one_poll_costs_three_calls_with_both_live(self):
        self.V.save_settings({"enabled": True, "follow_privacy": False})
        self.Y._default_client = self.yt
        self.active = [bc("wide", "s-main"), bc("tall", "s-vert")]
        snap = self.Y.snapshot(stream_key="main-key", max_age=0)
        self.assertEqual(sorted(self.calls), ["liveBroadcasts", "liveStreams", "videos"])
        self.assertEqual((snap["broadcast"]["viewers"], snap["vertical"]["broadcast"]["viewers"]), (3, 4))
        self.assertEqual([b["viewers"] for b in snap["live_broadcasts"]], [3, 4])

    def test_poll_slows_down_while_live_and_healthy(self):
        self.Y._default_client = self.yt
        self.active = [bc("wide", "s-main")]
        snap = self.Y.snapshot(stream_key="main-key", max_age=0)
        self.assertTrue(self.Y.snapshot_healthy(snap))
        # 60 s later: still served from the cache (healthy), no API call
        snap["at"] -= 60
        self.Y._write_snapshot(snap)
        self.calls.clear()
        self.Y.snapshot(stream_key="main-key")
        self.assertEqual(self.calls, [])
        # bad ingest: back to the fast poll
        snap["ingest"]["health"] = "noData"
        self.Y._write_snapshot(snap)
        self.Y.snapshot(stream_key="main-key")
        self.assertIn("liveBroadcasts", self.calls)


if __name__ == "__main__":
    unittest.main()
