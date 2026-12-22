#!/usr/bin/env python3
"""Notices a hardware video decoder that has stopped working while FFmpeg keeps running.

After a GPU hang the kernel can ban FFmpeg's GPU context. From then on every
picture fails ("hardware accelerator failed to decode picture"), but FFmpeg
does not exit and its frame counter keeps advancing, so the stream stays live
with a broken picture and no other health check sees it. Only a new FFmpeg
process gets a working decoder again.

    decode_guard.py filter STATE_FILE   FFmpeg's stderr on stdin, passed on to
                                        stdout; records failed pictures in
                                        STATE_FILE and hides the repeats (the
                                        flood is ~45 lines a second and pushes
                                        everything else out of the logs)
    decode_guard.py check STATE_FILE    exit 0 when the decoder is stuck
"""
import os
import re
import sys
import time

# One of these is printed for every picture the hardware decoder fails on.
FAILED_PICTURE = re.compile(rb"hardware accelerator failed to decode picture")
# Lines that come with a failed picture and repeat with it.
NOISE = re.compile(
    rb"hardware accelerator failed to decode picture"
    rb"|Failed to (begin|end) picture decode"
    rb"|Failed to (upload|render) [^\n]*decode"
    rb"|Decoding error: "
)
REPEATED = re.compile(rb"Last message repeated \d+ times")

STREAK_GAP = 3.0        # seconds without a failed picture end a streak
SHOW_FIRST = 9          # noise lines shown at the start of a streak
SUMMARY_EVERY = 30.0    # seconds between summaries while repeats are hidden

STUCK_SECONDS = 10.0    # a streak this long ...
STUCK_PICTURES = 30     # ... with at least this many failed pictures ...
STUCK_FRESH = 5.0       # ... and still going this recently means "stuck"


class Guard:
    """Line filter and streak bookkeeping. `now` is a monotonic clock."""

    def __init__(self, state_file=None):
        self.state_file = state_file
        self.start = None       # first failed picture of the current streak
        self.last = None        # most recent failed picture
        self.count = 0          # failed pictures in the streak
        self.shown = 0          # noise lines passed on in the streak
        self.hidden = 0         # failed pictures hidden since the last summary
        self.summary_at = None
        self.prev_hidden = False
        self.saved_at = None

    def feed(self, line, now):
        """Returns the lines (bytes, with newline) to pass on for `line`."""
        out = []
        if self.last is not None and now - self.last > STREAK_GAP:
            out += self._end_streak()
        if not NOISE.search(line):
            # "Last message repeated" belongs to the line before it
            if self.prev_hidden and REPEATED.search(line):
                return out
            self.prev_hidden = False
            out.append(line)
            return out
        if FAILED_PICTURE.search(line):
            if self.start is None:
                self.start = now
                self.summary_at = now + SUMMARY_EVERY
            self.last = now
            self.count += 1
            self._save(now)
        if self.start is None or self.shown < SHOW_FIRST:
            self.shown += 1
            self.prev_hidden = False
            out.append(line)
            return out
        self.prev_hidden = True
        if FAILED_PICTURE.search(line):
            self.hidden += 1
        if now >= self.summary_at:
            out += self._summary()
            self.summary_at = now + SUMMARY_EVERY
        return out

    def _summary(self):
        if not self.hidden:
            return []
        msg = "[decode-guard] hardware decoder failed on %d more pictures (repeats hidden)\n" % self.hidden
        self.hidden = 0
        return [msg.encode()]

    def _end_streak(self):
        out = self._summary()
        self.start = self.last = self.summary_at = None
        self.count = self.shown = 0
        self.prev_hidden = False
        return out

    def _save(self, now, force=False):
        if not self.state_file:
            return
        if not force and self.saved_at is not None and now - self.saved_at < 1.0:
            return
        self.saved_at = now
        try:
            tmp = self.state_file + ".tmp"
            with open(tmp, "w") as f:
                f.write("%.3f %.3f %d\n" % (self.start, self.last, self.count))
            os.replace(tmp, self.state_file)
        except OSError:
            pass


def read_state(state_file):
    try:
        with open(state_file) as f:
            start, last, count = f.read().split()
        return float(start), float(last), int(count)
    except (OSError, ValueError):
        return None


def is_stuck(state, now):
    """True when the streak in `state` is long, dense and still going."""
    if not state:
        return False
    start, last, count = state
    return (now - last <= STUCK_FRESH
            and last - start >= STUCK_SECONDS
            and count >= STUCK_PICTURES)


def run_filter(state_file):
    try:
        os.remove(state_file)
    except OSError:
        pass
    guard = Guard(state_file)
    out = sys.stdout.buffer
    for line in sys.stdin.buffer:
        for piece in guard.feed(line, time.monotonic()):
            out.write(piece)
        out.flush()
    return 0


def main(argv):
    if len(argv) == 3 and argv[1] == "filter":
        return run_filter(argv[2])
    if len(argv) == 3 and argv[1] == "check":
        state = read_state(argv[2])
        if is_stuck(state, time.monotonic()):
            print("%d pictures failed in %.0fs" % (state[2], state[1] - state[0]))
            return 0
        return 1
    sys.stderr.write(__doc__)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
