"""Chat quiz game: answer parsing, scoring, the chat line, quota budget."""
import os
import sys
import shutil
import random
import tempfile
import importlib
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

QUIZ = {"kind": "quiz", "category": "nature", "question": "Which fish is the lake best known for?",
        "choices": ["Lake trout", "Piranha", "Salmon shark", "Tilapia"], "answer": 0,
        "explanation": "Lake trout thrive in its cold, deep water.", "source": "ontario.ca"}
T0 = 1_800_000_000


def msg(cid, name, text, at):
    import datetime
    stamp = datetime.datetime.fromtimestamp(at, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%f")
    return {"snippet": {"type": "textMessageEvent", "displayMessage": text,
                        "publishedAt": stamp[:-3] + "+00:00"},
            "authorDetails": {"channelId": cid, "displayName": name}}


class FakeYT:
    def __init__(self, items, fail_token=False):
        self.items, self.fail_token = items, fail_token
        self.sent, self.calls = [], []

    def list_chat_messages(self, chat_id, page_token=None, max_results=2000):
        self.calls.append(page_token)
        if page_token and self.fail_token:
            raise RuntimeError("page token is not valid")
        return {"items": self.items, "nextPageToken": "tok2"}

    def send_chat_message(self, chat_id, text):
        self.sent.append(text)


class ChatGameTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.env_backup = dict(os.environ)
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        import lake_facts
        import chat_game
        self.L = importlib.reload(lake_facts)
        self.G = importlib.reload(chat_game)
        self.settings = self.L.sanitize_settings({"lake_name": "Lake Simcoe", "chat_enabled": True})

    def tearDown(self):
        os.environ.clear()
        os.environ.update(self.env_backup)
        shutil.rmtree(self.dir)

    # ---------------- reading answers ----------------

    def test_only_a_lone_letter_or_the_choice_text_is_an_answer(self):
        c = QUIZ["choices"]
        for text, want in (("a", 0), ("B", 1), (" c) ", 2), ("(d)", 3), ("D!", 3), ("lake trout", 0),
                           ("Piranha!", 1), ("a nice day", None), ("ab", None), ("E", None),
                           ("", None), ("I think B", None), ("d d d d", None)):
            self.assertEqual(self.G.parse_answer(text, c), want, text)
        self.assertIsNone(self.G.parse_answer("D", c[:3]))   # no D on a 3-choice quiz

    def test_last_answer_in_the_window_counts(self):
        messages = [
            msg("u1", "Ann", "B", T0 + 5), msg("u1", "Ann", "A", T0 + 6),     # changed her mind: A stands
            msg("u2", "Bob", "A", T0 + 9),
            msg("u3", "Cy", "A", T0 - 30),                                     # before the question
            msg("u4", "Dee", "A", T0 + 99),                                    # after the answer showed
            msg("u5", "Eve", "lovely sunset tonight", T0 + 7),
            {"snippet": {"type": "superChatEvent", "displayMessage": "A",
                         "publishedAt": "2027-01-15T08:00:08Z"},
             "authorDetails": {"channelId": "u6", "displayName": "Fay"}},
        ]
        got = self.G.collect_answers(messages, QUIZ["choices"], T0, T0 + 40)
        self.assertEqual([(cid, idx) for cid, _n, idx, _w in got], [("u1", 0), ("u2", 0)])

    def test_stale_answer_from_the_previous_quiz_is_replaced(self):
        # "B" for the last quiz landed just after it closed; the viewer then
        # answers this quiz with "A" - A is what counts
        yt = FakeYT([msg("v1", "Viewer", "A", T0 + 20), msg("v1", "Viewer", "B", T0 + 61)])
        self.G.play_round(QUIZ, "chat1", T0, T0 + 60, self.settings, yt=yt, now=T0 + 62)
        yt.items = [msg("v1", "Viewer", "A", T0 + 90)]
        r = self.G.play_round(QUIZ, "chat1", T0 + 55, T0 + 115, self.settings, yt=yt, now=T0 + 117)
        self.assertEqual((r["answers"], r["correct"]), (1, 1))
        self.assertEqual(r["picks"][0]["pick"], "A")

    def test_names_are_cleaned(self):
        self.assertEqual(self.G.clean_name("  @Lake\x00Fan\n🎣🎣  "), "LakeFan")
        self.assertEqual(self.G.clean_name("🎣"), "Viewer")
        self.assertEqual(len(self.G.clean_name("x" * 90)), 24)

    # ---------------- scoring ----------------

    def play(self, picks, at=T0):
        answers = [(cid, cid.title(), idx, at + i) for i, (cid, idx) in enumerate(picks)]
        return self.G.score_round(answers, 0, now=at)

    def test_points_streaks_and_fastest_bonus(self):
        s = self.play([("ann", 0), ("bob", 0), ("cy", 2)])
        self.assertEqual(s["winners"], ["Ann", "Bob"])
        self.assertEqual(s["wrong"], 1)
        p = self.G.load_players()["players"]
        self.assertEqual(p["ann"]["points"], 15)      # 10 + fastest 5
        self.assertEqual(p["bob"]["points"], 10)
        self.assertEqual(p["cy"]["points"], 0)
        self.play([("bob", 0)])
        s = self.play([("bob", 0), ("ann", 1)])
        self.assertEqual(s["streaks"], [("Bob", 3)])  # milestone at 3 in a row
        p = self.G.load_players()["players"]
        self.assertEqual(p["bob"]["points"], 10 + (10 + 2 + 5) + (10 + 4 + 5))
        self.assertEqual((p["ann"]["streak"], p["ann"]["best_streak"]), (0, 1))
        self.assertEqual([r["name"] for r in self.G.leaderboard()], ["Bob", "Ann"])

    def test_jab_only_at_miss_milestones(self):
        self.assertEqual(self.play([("cy", 1)])["jabs"], [])
        self.assertEqual(self.play([("cy", 1)])["jabs"], [])
        self.assertEqual(self.play([("cy", 1)])["jabs"], [("Cy", 3)])
        self.assertEqual(self.play([("cy", 1)])["jabs"], [])

    def test_hidden_players_are_never_named(self):
        self.play([("ann", 0)])
        self.assertTrue(self.G.set_hidden("ann"))
        s = self.play([("ann", 0), ("bob", 0)])
        self.assertEqual(s["winners"], ["Bob"])
        self.assertEqual([r["name"] for r in self.G.leaderboard()], ["Bob"])
        self.G.reset_leaderboard()
        self.assertTrue(self.G.load_players()["players"]["ann"]["hidden"])
        self.assertEqual(self.G.leaderboard(), [])

    # ---------------- the chat line ----------------

    def test_message_fits_and_names_winners(self):
        summary = {"answers": 40, "wrong": 2, "winners": [f"Player{i}" for i in range(38)],
                   "streaks": [("Player1", 5)], "jabs": [("Slowpoke", 3)]}
        for seed in range(30):
            text = self.G.compose_message(QUIZ, summary, self.settings, random.Random(seed))
            self.assertLessEqual(len(text), 200)
            self.assertIn("A. Lake trout", text)
            self.assertIn("@Player0", text)
            self.assertIn("more", text)

    def test_message_variants(self):
        rng = random.Random(1)
        none = {"answers": 0, "wrong": 0, "winners": [], "streaks": [], "jabs": []}
        self.assertEqual(self.G.compose_message(QUIZ, none, self.settings, rng), "")
        lost = dict(none, answers=2, wrong=2, jabs=[("Cy", 3)])
        text = self.G.compose_message(QUIZ, lost, self.settings, rng)
        self.assertIn("@Cy", text)
        text = self.G.compose_message(QUIZ, lost, dict(self.settings, chat_jabs=False), rng)
        self.assertNotIn("@Cy", text)

    # ---------------- a whole round and the quota ----------------

    def test_round_scores_posts_and_meters_quota(self):
        yt = FakeYT([msg("u1", "Ann", "A", T0 + 5), msg("u2", "Bob", "c", T0 + 8)])
        r = self.G.play_round(QUIZ, "chat1", T0, T0 + 40, self.settings, yt=yt, now=T0 + 40)
        self.assertEqual((r["answers"], r["correct"], r["posted"]), (2, 1, True))
        self.assertIn("@Ann", yt.sent[0])
        self.assertEqual(self.G.quota_used(now=T0 + 40), 55)
        # the next round continues from the saved page token
        self.G.play_round(QUIZ, "chat1", T0 + 100, T0 + 140, self.settings, yt=yt, now=T0 + 140)
        self.assertEqual(yt.calls, [None, "tok2"])

    def test_nobody_answered_means_no_post(self):
        yt = FakeYT([msg("u1", "Ann", "hello everyone", T0 + 5)])
        r = self.G.play_round(QUIZ, "chat1", T0, T0 + 40, self.settings, yt=yt, now=T0 + 40)
        self.assertFalse(r["posted"])
        self.assertEqual(yt.sent, [])
        self.assertEqual(self.G.quota_used(now=T0 + 40), 5)

    def test_budget_stops_posts_then_rounds(self):
        s = dict(self.settings, chat_quota_daily=30)
        yt = FakeYT([msg("u1", "Ann", "A", T0 + 5)])
        r = self.G.play_round(QUIZ, "chat1", T0, T0 + 40, s, yt=yt, now=T0 + 40)
        self.assertFalse(r["posted"])
        self.assertIn("quota", r["error"])
        self.assertEqual(self.G.load_players()["players"]["u1"]["correct"], 1)   # still scored
        self.G.spend(30, now=T0)
        self.assertEqual(self.G.ready(s, now=T0)[0], None)

    def test_expired_page_token_falls_back(self):
        yt = FakeYT([msg("u1", "Ann", "A", T0 + 5)], fail_token=True)
        self.G._update_state(lambda st: st.update(chat_id="chat1", page_token="old"))
        r = self.G.play_round(QUIZ, "chat1", T0, T0 + 40, self.settings, yt=yt, now=T0 + 40)
        self.assertEqual(r["answers"], 1)
        self.assertEqual(yt.calls, ["old", None])

    def test_ready_needs_a_live_chat_and_viewers(self):
        class YT:
            def __init__(self, snap):
                self.snap = snap

            def snapshot(self, max_age=None):
                return self.snap
        live = {"configured": True, "available": True,
                "broadcast": {"state": "active", "live_chat_id": "chat1", "viewers": 4}}
        self.assertEqual(self.G.ready(self.settings, now=T0, yt_module=YT(live))[0], ["chat1"])
        empty = dict(live, broadcast=dict(live["broadcast"], viewers=0))
        self.assertIsNone(self.G.ready(self.settings, now=T0, yt_module=YT(empty))[0])
        self.assertIsNone(self.G.ready(self.settings, now=T0, yt_module=YT({"configured": False}))[0])
        off = dict(self.settings, chat_enabled=False)
        self.assertIsNone(self.G.ready(off, now=T0, yt_module=YT(live))[0])

    def test_two_rooms_score_once_and_post_in_both(self):
        class TwoRooms(FakeYT):
            def __init__(self, rooms):
                super().__init__([])
                self.rooms, self.sent_to = rooms, []

            def list_chat_messages(self, chat_id, page_token=None, max_results=2000):
                self.calls.append((chat_id, page_token))
                return {"items": self.rooms[chat_id], "nextPageToken": "t-" + chat_id}

            def send_chat_message(self, chat_id, text):
                self.sent_to.append(chat_id)
                self.sent.append(text)
        m1 = dict(msg("u1", "Ann", "B", T0 + 5), id="m1")
        yt = TwoRooms({
            "wide": [m1, dict(msg("u2", "Bob", "B", T0 + 6), id="m2")],
            # Ann answers in the vertical chat too: her last answer counts once
            "tall": [dict(msg("u1", "Ann", "A", T0 + 7), id="m3"), dict(msg("u3", "Cy", "a", T0 + 8), id="m4")],
        })
        r = self.G.play_round(QUIZ, ["wide", "tall"], T0, T0 + 40, self.settings, yt=yt, now=T0 + 40)
        self.assertEqual((r["answers"], r["correct"], r["posted_rooms"]), (3, 2, 2))
        self.assertEqual(yt.sent_to, ["wide", "tall"])
        self.assertIn("@Ann", yt.sent[0])
        self.assertEqual(self.G.load_players()["players"]["u1"]["correct"], 1)
        self.assertEqual(self.G.quota_used(now=T0 + 40), 5 + 5 + 50 + 50)
        # each room continues from its own page token
        self.G.play_round(QUIZ, ["wide", "tall"], T0 + 100, T0 + 140, self.settings, yt=yt, now=T0 + 140)
        self.assertEqual(yt.calls[2:], [("wide", "t-wide"), ("tall", "t-tall")])

    def test_result_is_posted_only_where_somebody_answered(self):
        class TwoRooms(FakeYT):
            def __init__(self, rooms):
                super().__init__([])
                self.rooms, self.sent_to = rooms, []

            def list_chat_messages(self, chat_id, page_token=None, max_results=2000):
                return {"items": self.rooms[chat_id], "nextPageToken": "t-" + chat_id}

            def send_chat_message(self, chat_id, text):
                self.sent_to.append(chat_id)
                self.sent.append(text)
        yt = TwoRooms({"wide": [], "tall": [dict(msg("u1", "Ann", "B", T0 + 5), id="m1")]})
        r = self.G.play_round(QUIZ, ["wide", "tall"], T0, T0 + 40, self.settings, yt=yt, now=T0 + 40)
        self.assertEqual((r["answers"], r["posted_rooms"]), (1, 1))
        self.assertEqual(yt.sent_to, ["tall"])
        self.assertEqual(self.G.quota_used(now=T0 + 40), 5 + 5 + 50)

    def test_a_room_without_viewers_is_not_read(self):
        class YT:
            def __init__(self, tall_viewers, wide_viewers=4):
                self.t, self.w = tall_viewers, wide_viewers

            def snapshot(self, max_age=None):
                return {"configured": True, "available": True,
                        "broadcast": {"id": "w", "state": "active", "live_chat_id": "wide", "viewers": self.w},
                        "live_broadcasts": [{"id": "w", "live_chat_id": "wide", "viewers": self.w},
                                            {"id": "t", "live_chat_id": "tall", "viewers": self.t}]}
        self.assertEqual(self.G.chat_targets(self.settings, YT(0))[0], ["wide"])
        # unknown viewer count: still read
        self.assertEqual(self.G.chat_targets(self.settings, YT(None))[0], ["wide", "tall"])
        # only the vertical one is watched
        self.assertEqual(self.G.chat_targets(self.settings, YT(2, 0))[0], ["tall"])
        # nobody anywhere: the game waits
        self.assertIsNone(self.G.ready(self.settings, now=T0, yt_module=YT(0, 0))[0])

    def test_a_failing_second_room_does_not_spoil_the_round(self):
        class Flaky(FakeYT):
            def list_chat_messages(self, chat_id, page_token=None, max_results=2000):
                if chat_id == "tall":
                    raise RuntimeError("chat ended")
                return super().list_chat_messages(chat_id, page_token, max_results)
        yt = Flaky([msg("u1", "Ann", "A", T0 + 5)])
        r = self.G.play_round(QUIZ, ["wide", "tall"], T0, T0 + 40, self.settings, yt=yt, now=T0 + 40)
        self.assertEqual((r["answers"], r["posted"]), (1, True))
        self.assertIn("second chat", r["error"])

    def test_ready_finds_the_vertical_broadcasts_chat(self):
        class YT:
            def snapshot(self, max_age=None):
                return {"configured": True, "available": True,
                        "broadcast": {"id": "w", "state": "active", "live_chat_id": "wide", "viewers": 4},
                        "live_broadcasts": [{"id": "w", "live_chat_id": "wide", "viewers": 4},
                                            {"id": "t", "live_chat_id": "tall", "viewers": 3}]}
        ids, viewers, _ = self.G.chat_targets(self.settings, YT())
        self.assertEqual((ids, viewers), (["wide", "tall"], 7))
        self.assertEqual(self.G.ready(self.settings, now=T0, yt_module=YT())[0], ["wide", "tall"])
        only_main = dict(self.settings, chat_all_broadcasts=False)
        self.assertEqual(self.G.chat_targets(only_main, YT())[0], ["wide"])

    def test_extra_video_id_setting(self):
        v = self.L.video_id
        self.assertEqual(v("https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=1"), "dQw4w9WgXcQ")
        self.assertEqual(v("https://youtube.com/live/dQw4w9WgXcQ?si=x"), "dQw4w9WgXcQ")
        self.assertEqual(v("dQw4w9WgXcQ"), "dQw4w9WgXcQ")
        self.assertEqual(v("not an id"), "")

    def test_stream_delay_auto_and_manual(self):
        class YT:
            def __init__(self, latency):
                self.latency = latency

            def snapshot(self, max_age=None):
                return {"broadcast": {"latency": self.latency}}
        self.assertEqual(self.G.stream_delay(self.settings, YT("normal"))[0], 30)
        self.assertEqual(self.G.stream_delay(self.settings, YT("ultraLow"))[0], 7)
        self.assertEqual(self.G.stream_delay(self.settings, YT(None))[0], 30)
        manual = dict(self.settings, chat_delay_auto=False, chat_delay_seconds=22)
        self.assertEqual(self.G.stream_delay(manual, YT("low")), (22, "manual"))

    def test_early_answers_to_the_next_quiz_survive_a_late_read(self):
        # round 1 is read at T0+70, by which time an answer to quiz 2 (shown
        # at T0+50) is already in the chat; it must count for quiz 2 only
        yt = FakeYT([msg("u1", "Ann", "A", T0 + 5), msg("u2", "Bob", "A", T0 + 65)])
        r1 = self.G.play_round(QUIZ, "chat1", T0, T0 + 60, self.settings, yt=yt, now=T0 + 70)
        yt.items = []
        r2 = self.G.play_round(QUIZ, "chat1", T0 + 50, T0 + 110, self.settings, yt=yt, now=T0 + 120)
        self.assertEqual((r1["answers"], r2["answers"]), (1, 1))
        self.assertEqual(self.G.load_players()["players"]["u2"]["correct"], 1)

    def test_leaderboard_card_renders_at_the_box_size(self):
        try:
            import PIL  # noqa: F401
        except ImportError:
            self.skipTest("Pillow not installed")
        rows = [{"name": f"Player number {i} with a long name", "points": 1000 - i * 37} for i in range(5)]
        for w, h in ((1100, 420), (420, 700), (300, 120)):
            self.assertEqual(self.G.render_leaderboard(rows, w, h, self.settings).size, (w, h))


if __name__ == "__main__":
    unittest.main()
