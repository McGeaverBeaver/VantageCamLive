"""Public snapshot: the picture, and a listener that serves one address only."""
import os
import sys
import shutil
import tempfile
import importlib
import subprocess
import unittest
import http.client

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

HAVE_FFMPEG = shutil.which("ffmpeg") is not None


class PublicSnapshotTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.env_backup = dict(os.environ)
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        os.environ["PUBLIC_SNAPSHOT_DIR"] = os.path.join(self.dir, "public")
        os.environ.pop("PUBLIC_SNAPSHOT_PORT", None)
        import public_snapshot
        self.P = importlib.reload(public_snapshot)
        self.server = None

    def tearDown(self):
        if self.server:
            self.server.shutdown()
            self.server.server_close()
        os.environ.clear()
        os.environ.update(self.env_backup)
        shutil.rmtree(self.dir)

    def put_image(self, data=b"\xff\xd8fake\xff\xd9", age=0):
        os.makedirs(self.P.IMAGE_DIR, exist_ok=True)
        with open(self.P.IMAGE_FILE, "wb") as f:
            f.write(data)
        if age:
            old = os.path.getmtime(self.P.IMAGE_FILE) - age
            os.utime(self.P.IMAGE_FILE, (old, old))

    def request(self, method, path, body=None):
        if self.server is None:
            self.server = self.P.start_server(0)
        conn = http.client.HTTPConnection("127.0.0.1", self.server.server_address[1], timeout=5)
        conn.request(method, path, body=body)
        r = conn.getresponse()
        data = r.read()
        conn.close()
        return r, data

    def test_settings_are_cleaned(self):
        s = self.P.save_settings({"enabled": "yes", "interval_minutes": 0, "label": "Cook's Bay: [live] {x}\n%{pts}"})
        self.assertEqual(s, {"enabled": True, "interval_minutes": 1, "label": "Cook's Bay: [live] {x} %{pts}"})
        self.assertEqual(self.P.sanitize({"interval_minutes": 999})["interval_minutes"], 60)
        self.assertEqual(self.P.load_settings(), s)
        self.assertEqual(self.P.sanitize({}), {"enabled": False, "interval_minutes": 5, "label": ""})
        os.environ["PUBLIC_SNAPSHOT_PORT"] = "nonsense"
        self.assertEqual(self.P.port(), 9997)

    def test_serves_the_picture_and_nothing_else(self):
        self.put_image()
        r, data = self.request("GET", "/snapshot.jpg")
        self.assertEqual((r.status, r.getheader("Content-Type"), data), (200, "image/jpeg", b"\xff\xd8fake\xff\xd9"))
        self.assertTrue(r.getheader("Last-Modified"))
        self.assertIsNone(r.getheader("Set-Cookie"))
        r, data = self.request("GET", "/snapshot.jpg?t=123")           # cache-busting query is fine
        self.assertEqual(r.status, 200)
        r, data = self.request("HEAD", "/snapshot.jpg")
        self.assertEqual((r.status, data), (200, b""))
        for path in ("/", "/api/status", "/login", "/snapshot.jpg/../admin_ui.html", "/snapshot.jpg/",
                     "/../../etc/passwd", "/status.json", "/snapshot.jpg.tmp"):
            r, _ = self.request("GET", path)
            self.assertEqual(r.status, 404, path)
        for method in ("POST", "PUT", "DELETE", "OPTIONS"):
            r, _ = self.request(method, "/snapshot.jpg", body=b"x")
            self.assertEqual(r.status, 501, method)

    def test_no_picture_or_an_old_one_is_not_served(self):
        r, _ = self.request("GET", "/snapshot.jpg")
        self.assertEqual(r.status, 503)
        self.put_image(age=self.P.MAX_SERVE_AGE + 60)
        r, _ = self.request("GET", "/snapshot.jpg")
        self.assertEqual(r.status, 503)
        self.assertFalse(self.P.view()["status"]["has_image"])

    def test_failed_grab_keeps_the_last_picture_and_hides_passwords(self):
        self.put_image(b"\xff\xd8good\xff\xd9")

        def fail(cmd, **kw):
            return subprocess.CompletedProcess(cmd, 1, b"", b"rtsp://admin:hunter2@10.0.0.5/stream: Connection refused")
        ok, message = self.P.capture(source="rtsp://127.0.0.1:8554/cam", run=fail)
        self.assertFalse(ok)
        self.assertNotIn("hunter2", message)
        with open(self.P.IMAGE_FILE, "rb") as f:
            self.assertEqual(f.read(), b"\xff\xd8good\xff\xd9")

        def half(cmd, **kw):                                            # exit 0 but a cut-off file
            with open(cmd[-1], "wb") as f:
                f.write(b"\xff\xd8half")
            return subprocess.CompletedProcess(cmd, 0, b"", b"")
        ok, message = self.P.capture(source="rtsp://127.0.0.1:8554/cam", run=half)
        self.assertEqual((ok, message), (False, "the picture was incomplete"))
        with open(self.P.IMAGE_FILE, "rb") as f:
            self.assertEqual(f.read(), b"\xff\xd8good\xff\xd9")
        self.assertEqual(self.P.capture(source="")[0], False)

    def test_grab_command(self):
        cmd = self.P.grab_command("rtsp://127.0.0.1:8554/cam", "/tmp/x.jpg")
        self.assertIn("-rtsp_transport", cmd)
        self.assertIn("min(1920,iw)", cmd[cmd.index("-vf") + 1])
        self.assertNotIn("drawtext", " ".join(cmd))
        self.P.FONT_PATH = __file__                                     # any file that exists
        os.makedirs(self.P.IMAGE_DIR)
        cmd = self.P.grab_command("rtsp://x/cam", "/tmp/x.jpg", "it's 100%: [a]")
        vf = cmd[cmd.index("-vf") + 1]
        self.assertIn("expansion=none", vf)
        self.assertNotIn("it's", vf)                                    # the text never enters the filter
        with open(self.P.LABEL_FILE) as f:
            self.assertEqual(f.read(), "it's 100%: [a]")

    @unittest.skipUnless(HAVE_FFMPEG, "needs ffmpeg")
    def test_real_picture_is_scaled_to_fit_1920x1080(self):
        clip = os.path.join(self.dir, "cam.mkv")
        subprocess.run(["ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=2560x1440:rate=5",
                        "-frames:v", "3", "-c:v", "mjpeg", clip], check=True)
        ok, message = self.P.capture(self.P.sanitize({"label": "Cook's Bay Labs"}), source=clip, now=5000)
        self.assertTrue(ok, message)
        status = self.P.view()["status"]
        self.assertEqual((status["width"], status["height"], status["last_ok"]), (1920, 1080, 5000))
        self.assertTrue(status["has_image"])
        small = os.path.join(self.dir, "small.mkv")
        subprocess.run(["ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=5",
                        "-frames:v", "3", "-c:v", "mjpeg", small], check=True)
        self.assertTrue(self.P.capture(source=small)[0])
        self.assertEqual(self.P.view()["status"]["width"], 1280)          # never scaled up


if __name__ == "__main__":
    unittest.main()
