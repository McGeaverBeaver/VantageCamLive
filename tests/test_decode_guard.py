"""GPU decode guard: spots a hardware decoder that fails on every picture."""
import os
import subprocess
import sys
import tempfile
import time
import unittest

ROOT = os.path.join(os.path.dirname(__file__), "..")
sys.path.insert(0, ROOT)

import decode_guard as G

# One failed picture as FFmpeg 8.1 logs it (taken from the 2026-12-22 incident)
PICTURE = [
    b"[hevc @ 0x1458da5487c0] Failed to end picture decode issue: 23 (internal decoding error).\n",
    b"[hevc @ 0x1458da5487c0] hardware accelerator failed to decode picture\n",
    b"[vist#0:0/hevc @ 0x1458da5c9640] [dec:hevc @ 0x1458da544380] Decoding error: I/O error\n",
]


def flood(guard, start, seconds, fps=20):
    """Feeds `seconds` of failed pictures; returns everything passed on."""
    out = []
    for i in range(int(seconds * fps)):
        for line in PICTURE:
            out += guard.feed(line, start + i / fps)
    return out


class GuardTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.state = os.path.join(self.dir, "hwdec.state")

    def test_every_picture_failing_is_stuck(self):
        g = G.Guard(self.state)
        flood(g, 1000.0, 12)
        g._save(1012.0, force=True)
        self.assertTrue(G.is_stuck(G.read_state(self.state), 1012.5))

    def test_short_burst_is_not_stuck(self):
        g = G.Guard(self.state)
        flood(g, 1000.0, 4)          # a damaged stretch up to the next keyframe
        g._save(1004.0, force=True)
        self.assertFalse(G.is_stuck(G.read_state(self.state), 1004.5))

    def test_old_streak_is_not_stuck(self):
        g = G.Guard(self.state)
        flood(g, 1000.0, 12)
        g._save(1012.0, force=True)
        self.assertFalse(G.is_stuck(G.read_state(self.state), 1030.0))

    def test_separate_bursts_do_not_add_up(self):
        g = G.Guard(self.state)
        for n in range(6):           # 2s of errors every 10s
            flood(g, 1000.0 + n * 10, 2)
        g._save(1052.0, force=True)
        self.assertFalse(G.is_stuck(G.read_state(self.state), 1052.5))

    def test_a_few_stray_errors_are_not_stuck(self):
        g = G.Guard(self.state)
        for i in range(8):           # one failed picture every 2s for 16s
            for line in PICTURE:
                g.feed(line, 1000.0 + i * 2)
        g._save(1016.0, force=True)
        self.assertFalse(G.is_stuck(G.read_state(self.state), 1016.5))

    def test_missing_or_broken_state_is_not_stuck(self):
        self.assertFalse(G.is_stuck(G.read_state(self.state), 5.0))
        with open(self.state, "w") as f:
            f.write("nonsense")
        self.assertFalse(G.is_stuck(G.read_state(self.state), 5.0))

    def test_flood_is_hidden_after_the_first_lines(self):
        g = G.Guard()
        out = flood(g, 1000.0, 65)
        shown = [l for l in out if b"decode-guard" not in l]
        summaries = [l for l in out if b"decode-guard" in l]
        self.assertEqual(len(shown), G.SHOW_FIRST)
        self.assertEqual(len(summaries), 2)
        self.assertIn(b"600 more pictures", summaries[1])

    def test_other_lines_always_pass(self):
        g = G.Guard()
        flood(g, 1000.0, 5)
        line = b"[rtsp @ 0x1] max delay reached. need to consume packet\n"
        self.assertEqual(g.feed(line, 1005.0), [line])

    def test_repeat_marker_of_a_hidden_line_is_hidden(self):
        g = G.Guard()
        flood(g, 1000.0, 5)
        self.assertEqual(g.feed(b"    Last message repeated 1 times\n", 1005.0), [])
        # ... but not when it follows an ordinary line
        g.feed(b"something else\n", 1005.1)
        rep = b"    Last message repeated 3 times\n"
        self.assertEqual(g.feed(rep, 1005.2), [rep])

    def test_new_streak_shows_its_first_lines_again(self):
        g = G.Guard()
        flood(g, 1000.0, 5)
        out = flood(g, 1100.0, 5)
        self.assertEqual(len([l for l in out if b"decode-guard" not in l]), G.SHOW_FIRST)
        self.assertEqual(g.count, 100)

    def test_command_line_filter_and_check(self):
        script = os.path.join(ROOT, "decode_guard.py")
        p = subprocess.Popen([sys.executable, "-u", script, "filter", self.state],
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        check = lambda: subprocess.run([sys.executable, script, "check", self.state],
                                       capture_output=True, text=True)
        p.stdin.write(b"ordinary line\n")
        p.stdin.flush()
        self.assertEqual(p.stdout.readline(), b"ordinary line\n")
        self.assertEqual(check().returncode, 1)
        end = time.monotonic() + 11.5
        while time.monotonic() < end:
            for line in PICTURE:
                p.stdin.write(line)
            p.stdin.flush()
            time.sleep(0.05)
        r = check()
        self.assertEqual(r.returncode, 0, r.stdout)
        self.assertIn("pictures failed", r.stdout)
        p.stdin.close()
        p.stdout.close()
        p.wait(timeout=5)


class SupervisorRulesTest(unittest.TestCase):
    """The fault bookkeeping in start.sh (the "GPU DECODE GUARD" block)."""

    def run_block(self, script):
        with open(os.path.join(ROOT, "start.sh")) as f:
            text = f.read()
        a = text.index("# --- GPU DECODE GUARD ---")
        b = text.index('# The camera relay is "ready"')
        harness = (
            'RUNTIME_DIR=/tmp\nlog() { echo "LOG $*"; }\nrecord_event() { echo "EVENT $1 $2"; }\n'
            'COMPOSITE_MODE=gpu\nCOMPOSITE_DECIDED=1\nPROBE_RC=0\n'
            'probe_camera_size() { return 0; }\nprobe_mode() { echo "PROBE $1"; return $PROBE_RC; }\n'
            + text[a:b] + "\n" + script
        )
        r = subprocess.run(["bash", "-c", harness], capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)
        return r.stdout

    def test_first_fault_returns_to_the_gpu_when_the_test_passes(self):
        out = self.run_block('note_gpu_decode_fault x; gpu_recovery_decide\n'
                             'gpu_decode_on_hold && echo HOLD; echo "decided=$COMPOSITE_DECIDED"')
        self.assertIn("PROBE gpu", out)
        self.assertNotIn("HOLD", out)
        self.assertIn("decided=1", out)

    def test_failed_test_moves_the_camera_to_cpu_decode(self):
        out = self.run_block('PROBE_RC=1; note_gpu_decode_fault x; gpu_recovery_decide\n'
                             'gpu_decode_on_hold && echo HOLD; echo "decided=$COMPOSITE_DECIDED next=$GPU_HOLD_MINUTES"')
        self.assertIn("HOLD", out)
        self.assertIn("decided=0 next=60", out)
        self.assertIn("EVENT gpu_decode_fault error", out)

    def test_second_fault_goes_to_cpu_decode_without_testing(self):
        out = self.run_block('note_gpu_decode_fault x; gpu_recovery_decide; note_gpu_decode_fault x\n'
                             'echo "count=$GPU_FAULT_COUNT"; gpu_recovery_decide; gpu_decode_on_hold && echo HOLD')
        self.assertEqual(out.count("PROBE gpu"), 1)
        self.assertIn("count=2", out)
        self.assertIn("HOLD", out)

    def test_old_faults_are_forgotten(self):
        out = self.run_block('GPU_FAULT_TIMES="$(( $(date +%s) - 1000 ))"; note_gpu_decode_fault x\n'
                             'echo "count=$GPU_FAULT_COUNT"')
        self.assertIn("count=1", out)

    def test_hold_runs_out_and_doubles_up_to_four_hours(self):
        out = self.run_block('for i in 1 2 3 4 5; do gpu_decode_start_hold why >/dev/null; done; echo "next=$GPU_HOLD_MINUTES"\n'
                             'gpu_decode_hold_over && echo EARLY\n'
                             'GPU_DECODE_HOLD_UNTIL=$(( $(date +%s) - 1 )); gpu_decode_hold_over && echo OVER')
        self.assertIn("next=240", out)
        self.assertNotIn("EARLY", out)
        self.assertIn("OVER", out)

    def test_plain_restart_holds_on_the_second_fault(self):
        out = self.run_block('note_gpu_decode_fault x; gpu_fault_plain_restart; gpu_decode_on_hold && echo HOLD1\n'
                             'note_gpu_decode_fault x; gpu_fault_plain_restart; gpu_decode_on_hold && echo HOLD2')
        self.assertNotIn("HOLD1", out)
        self.assertIn("HOLD2", out)


if __name__ == "__main__":
    unittest.main()
