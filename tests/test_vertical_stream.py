"""Vertical 9:16 stream: settings, start.sh facts, relay destination, status."""
import os
import sys
import json
import shutil
import tempfile
import importlib
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))


class VerticalStreamTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.env_backup = dict(os.environ)
        for env in ("RTSP_SOURCE", "YOUTUBE_KEY", "SIMULCAST_URLS", "YOUTUBE_VERTICAL_KEY", "YOUTUBE_URL"):
            os.environ.pop(env, None)
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        os.environ["VANTAGECAM_RUNTIME_DIR"] = os.path.join(self.dir, "run")
        os.environ["VANTAGECAM_SECRETS_FILE"] = os.path.join(self.dir, "secrets.json")
        os.environ["VANTAGECAM_DOCKER_SECRETS_DIR"] = os.path.join(self.dir, "run_secrets")
        import secrets_store
        import vertical_stream
        import relays
        self.S = importlib.reload(secrets_store)
        self.V = importlib.reload(vertical_stream)
        self.R = importlib.reload(relays)

    def tearDown(self):
        os.environ.clear()
        os.environ.update(self.env_backup)
        shutil.rmtree(self.dir)

    def facts(self, text):
        out = {}
        for line in text.strip().splitlines():
            k, _, v = line.partition("=")
            out[k] = v.strip("'")
        return out

    def test_off_by_default_with_the_centre_crop(self):
        s = self.V.load_settings()
        self.assertFalse(s["enabled"])
        self.assertEqual((s["resolution"], s["bitrate_kbps"]), ("1080x1920", 6000))
        self.assertEqual(self.V.crop_filter(), "crop=810:1440:875:0")
        f = self.facts(self.V.shell_facts())
        self.assertEqual(f["VERTICAL_ENABLED"], "false")
        self.assertEqual((f["VERTICAL_W"], f["VERTICAL_H"]), ("1080", "1920"))

    def test_sanitize(self):
        s = self.V.sanitize({"enabled": 1, "url": "http://evil/", "resolution": "4k",
                             "bitrate_kbps": "999999"})
        self.assertEqual(s, {"enabled": True, "url": self.V.DEFAULT_URL,
                             "resolution": "1080x1920", "bitrate_kbps": 20000,
                             "follow_privacy": True})
        s = self.V.sanitize({"url": "rtmps://a.rtmps.youtube.com:443/live2/", "resolution": "810x1440"})
        self.assertEqual(s["url"], "rtmps://a.rtmps.youtube.com:443/live2")
        self.assertEqual(self.V.RESOLUTIONS[s["resolution"]], (810, 1440))

    def test_resave_changes_the_signature(self):
        self.V.save_settings({"enabled": True})
        a = self.V.signature(self.V.load_settings())
        os.utime(self.V.SETTINGS_FILE, ns=(1, 1))
        self.assertNotEqual(a, self.V.signature(self.V.load_settings()))

    def test_relay_gets_a_vertical_destination_only_when_on_with_a_key(self):
        self.S.set_secret("youtube_key", "main-key-1111")
        self.S.set_secret("youtube_vertical_key", "vert-key-2222")
        names = [d[0] for d in self.R.destinations()]
        self.assertEqual(names, ["youtube"])            # still off
        self.V.save_settings({"enabled": True})
        dests = self.R.destinations()
        self.assertEqual([d[0] for d in dests], ["youtube", "vertical"])
        self.assertEqual(dests[1][1], "rtmp://a.rtmp.youtube.com/live2/vert-key-2222")
        facts = self.facts(self.R.shell_facts())
        self.assertTrue(facts["RELAY_VERTICAL_URL"].startswith("rtmp://127.0.0.1:19351/vcl/"))
        self.assertNotIn("vert-key", facts["RELAY_VERTICAL_URL"])
        self.assertEqual(facts["VERTICAL_LOCAL_URL"], "rtsp://127.0.0.1:8554/vertical")
        self.assertEqual(facts["RELAY_SIMULCAST_URLS"], "")
        # the encoders may publish/read the loopback vertical path
        perms = self.R.render_mediamtx()["authInternalUsers"][0]["permissions"]
        self.assertIn({"action": "publish", "path": "vertical"}, perms)
        with open(self.R.RELAY_CONF) as f:
            self.assertEqual(json.load(f)["destinations"][1]["name"], "vertical")

    def test_key_is_a_masked_encoder_secret(self):
        self.assertEqual(self.S.BY_NAME["youtube_vertical_key"][3:], ("key", "encoder"))
        self.S.set_secret("youtube_vertical_key", "abcd-efgh-ijkl-mnop")
        self.assertNotIn("abcd-efgh-ijkl-mnop", json.dumps(self.V.view()))

    def test_status(self):
        self.assertEqual(self.V.read_status()["state"], "off")
        self.V.write_status("streaming", now=1000)
        st = self.V.read_status(now=1010)
        self.assertEqual((st["state"], st["last_streaming"]), ("streaming", 1000))
        # a forwarder that stopped reporting is not shown as streaming
        self.assertEqual(self.V.read_status(now=2000)["state"], "retrying")
        self.V.write_status("retrying", "boom", now=2000)
        self.assertEqual(self.V.read_status(now=2001)["last_streaming"], 1000)


if __name__ == "__main__":
    unittest.main()
