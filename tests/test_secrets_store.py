"""Secrets store: lookup order, migration, permissions, validation."""
import os
import sys
import json
import shutil
import tempfile
import importlib
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))


class StoreTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.env_backup = dict(os.environ)
        for env in ("RTSP_SOURCE", "YOUTUBE_KEY", "SIMULCAST_URLS", "ADMIN_PASS", "HA_TOKEN",
                    "YOUTUBE_KEY_FILE", "MQTT_PASS"):
            os.environ.pop(env, None)
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        os.environ["VANTAGECAM_SECRETS_FILE"] = os.path.join(self.dir, "secrets.json")
        os.environ["VANTAGECAM_DOCKER_SECRETS_DIR"] = os.path.join(self.dir, "run_secrets")
        import secrets_store
        self.s = importlib.reload(secrets_store)
        self.logs = []

    def tearDown(self):
        os.environ.clear()
        os.environ.update(self.env_backup)
        shutil.rmtree(self.dir)

    def migrate(self):
        return self.s.migrate(log=self.logs.append)

    def stored(self):
        with open(self.s.SECRETS_FILE) as f:
            return json.load(f)["secrets"]

    def test_migrates_env_into_0600_store(self):
        os.environ["YOUTUBE_KEY"] = "abcd-efgh-ijkl-mnop"
        os.environ["RTSP_SOURCE"] = "rtsp://u:pw123456@cam/x"
        ok, unset = self.migrate()
        self.assertTrue(ok)
        self.assertEqual(set(unset), {"YOUTUBE_KEY", "RTSP_SOURCE"})
        self.assertEqual(self.stored()["youtube_key"], "abcd-efgh-ijkl-mnop")
        self.assertEqual(os.stat(self.s.SECRETS_FILE).st_mode & 0o777, 0o600)
        joined = "\n".join(self.logs)
        self.assertIn("Migrated YOUTUBE_KEY", joined)
        self.assertNotIn("abcd-efgh", joined)
        self.assertNotIn("pw123456", joined)

    def test_store_wins_after_env_removed(self):
        os.environ["YOUTUBE_KEY"] = "abcd-efgh-ijkl-mnop"
        self.migrate()
        del os.environ["YOUTUBE_KEY"]
        self.assertEqual(self.s.lookup("youtube_key"), ("abcd-efgh-ijkl-mnop", "store"))

    def test_webui_replacement_survives_stale_env(self):
        os.environ["YOUTUBE_KEY"] = "old-key-1111-2222"
        self.migrate()
        self.s.set_secret("youtube_key", "new-key-3333-4444")
        self.migrate()   # same old env value still on the container
        self.assertEqual(self.s.get("youtube_key"), "new-key-3333-4444")

    def test_changed_env_is_taken_over(self):
        os.environ["YOUTUBE_KEY"] = "old-key-1111-2222"
        self.migrate()
        os.environ["YOUTUBE_KEY"] = "rotated-key-5555"
        self.migrate()
        self.assertEqual(self.s.get("youtube_key"), "rotated-key-5555")

    def test_camera_url_without_credentials_stays_in_env(self):
        os.environ["RTSP_SOURCE"] = "rtsp://192.168.1.5:554/stream"
        ok, unset = self.migrate()
        self.assertNotIn("RTSP_SOURCE", unset)
        self.assertNotIn("rtsp_source", self.stored())
        self.assertEqual(self.s.lookup("rtsp_source")[1], "environment")

    def test_admin_password_generated_once_and_never_logged(self):
        self.migrate()
        pw = self.s.get("admin_pass")
        self.assertGreaterEqual(len(pw), 20)
        self.assertNotIn(pw, "\n".join(self.logs))
        self.migrate()
        self.assertEqual(self.s.get("admin_pass"), pw)

    def test_existing_admin_password_is_kept(self):
        os.environ["ADMIN_PASS"] = "my-own-password"
        self.migrate()
        self.assertEqual(self.s.get("admin_pass"), "my-own-password")

    def test_docker_secret_and_file_precedence(self):
        os.makedirs(self.s.DOCKER_SECRETS_DIR)
        with open(os.path.join(self.s.DOCKER_SECRETS_DIR, "youtube_key"), "w") as f:
            f.write("docker-key-1234\n")
        self.s.set_secret("youtube_key", "store-key-9999")
        self.assertEqual(self.s.lookup("youtube_key"), ("docker-key-1234", "docker_secret"))
        alt = os.path.join(self.dir, "alt")
        with open(alt, "w") as f:
            f.write("file-key-5678")
        os.environ["YOUTUBE_KEY_FILE"] = alt
        self.assertEqual(self.s.lookup("youtube_key"), ("file-key-5678", "file:YOUTUBE_KEY_FILE"))

    def test_loose_permissions_are_tightened(self):
        self.s.set_secret("ha_token", "tok-123456")
        os.chmod(self.s.SECRETS_FILE, 0o644)
        self.assertTrue(self.s.ensure_permissions())
        self.assertEqual(os.stat(self.s.SECRETS_FILE).st_mode & 0o777, 0o600)

    def test_validation(self):
        self.assertTrue(self.s.validate("rtsp_source", "http://x"))
        self.assertTrue(self.s.validate("youtube_key", "abc def"))
        self.assertTrue(self.s.validate("youtube_key", "abc\n"))
        self.assertTrue(self.s.validate("simulcast_urls", "rtmp://host/only-app"))
        self.assertEqual(self.s.validate("simulcast_urls", "rtmp://h/app/k1, rtmps://h2/app/k2"), "")

    def test_describe_never_contains_values(self):
        self.s.set_secret("youtube_key", "abcd-efgh-ijkl-mnop")
        self.s.set_secret("rtsp_source", "rtsp://u:pw123456@cam:554/x")
        self.s.set_secret("simulcast_urls", "rtmp://h/app/simkey99999")
        blob = json.dumps(self.s.describe())
        for leak in ("abcd-efgh", "pw123456", "simkey99999"):
            self.assertNotIn(leak, blob)
        self.assertIn("rtsp://***:***@cam:554/x", blob)

    def test_rtmp_split(self):
        self.assertEqual(self.s.rtmp_split("rtmps://a.rtmps.youtube.com/live2/KEY"),
                         ("rtmps", "a.rtmps.youtube.com", 443, "live2", "KEY"))
        self.assertEqual(self.s.rtmp_split("rtmp://x.facebook.com:80/rtmp/FB-1?s_bl=1"),
                         ("rtmp", "x.facebook.com", 80, "rtmp", "FB-1?s_bl=1"))
        self.assertIsNone(self.s.rtmp_split("srt://h:1/x"))


if __name__ == "__main__":
    unittest.main()
