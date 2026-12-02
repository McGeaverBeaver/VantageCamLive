"""Lake Facts: cost caps, fact-check filtering, refill policy, rendering."""
import os
import sys
import json
import shutil
import random
import tempfile
import importlib
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))


def gemini_reply(items_or_verdicts, queries=("lake history",), chunks=("ontario.ca", "wikipedia.org"),
                 supports=(), tokens=(1000, 500, 200, 3000)):
    """A generateContent response shaped like Google's."""
    text = json.dumps(items_or_verdicts)
    return {
        "candidates": [{
            "content": {"parts": [{"text": "```json\n" + text + "\n```"}]},
            "finishReason": "STOP",
            "groundingMetadata": {
                "webSearchQueries": list(queries),
                "groundingChunks": [{"web": {"uri": "https://vertexaisearch/x", "title": t}} for t in chunks],
                "groundingSupports": [{"segment": {"text": seg}, "groundingChunkIndices": idx}
                                      for seg, idx in supports],
            },
        }],
        "usageMetadata": {"promptTokenCount": tokens[0], "candidatesTokenCount": tokens[1],
                          "thoughtsTokenCount": tokens[2], "toolUsePromptTokenCount": tokens[3]},
    }


FACT_A = {"kind": "fact", "category": "history", "headline": "Steamers arrive",
          "text": "The first passenger steamer began service on the lake in 1877, carrying mail too.",
          "source": "ontario.ca"}
FACT_B = {"kind": "fact", "category": "legends", "headline": "The serpent",
          "text": "Local legend says a giant serpent lives in the deepest part of the lake.",
          "source": "made-up-site.com"}
QUIZ = {"kind": "quiz", "category": "nature", "question": "Which fish is the lake best known for?",
        "choices": ["Lake trout", "Piranha", "Salmon shark"], "answer": 0,
        "explanation": "Lake trout thrive in its cold, deep water.", "source": "wikipedia.org"}


class LakeFactsTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.env_backup = dict(os.environ)
        os.environ["VANTAGECAM_CONFIG_DIR"] = self.dir
        os.environ["VANTAGECAM_SECRETS_FILE"] = os.path.join(self.dir, "secrets.json")
        os.environ["VANTAGECAM_DOCKER_SECRETS_DIR"] = os.path.join(self.dir, "run_secrets")
        import lake_facts
        self.L = importlib.reload(lake_facts)
        self.settings = self.L.sanitize_settings({"lake_name": "Lake of Bays", "batch_size": 10})
        self.now = 1_800_000_000

    def tearDown(self):
        os.environ.clear()
        os.environ.update(self.env_backup)
        shutil.rmtree(self.dir)

    def caller(self, *responses):
        queue = [self.L.parse_response(r) for r in responses]
        self.prompts = []

        def call(prompt):
            self.prompts.append(prompt)
            return queue.pop(0)
        return call

    # ---------------- accuracy guard ----------------

    def test_only_fact_checked_items_are_kept(self):
        gen = gemini_reply([FACT_A, FACT_B, QUIZ])
        check = gemini_reply([{"n": 1, "verdict": "true", "source": "ontario.ca"},
                              {"n": 2, "verdict": "unsure"},
                              {"n": 3, "verdict": "true", "source": "not-searched.net"}])
        r = self.L.generate_batch(self.settings, caller=self.caller(gen, check), now=self.now)
        self.assertTrue(r["ok"], r)
        items = self.L.load_bank()["items"]
        self.assertEqual([it.get("headline") or it.get("question") for it in items],
                         ["Steamers arrive", QUIZ["question"]])
        # a source is only shown when Google actually returned it
        self.assertEqual(items[0]["source"], "ontario.ca")
        self.assertIn(items[1]["source"], ("ontario.ca", "wikipedia.org"))
        self.assertIn("look up each", self.prompts[1])

    def test_unsearched_fact_check_keeps_nothing(self):
        gen = gemini_reply([FACT_A], queries=(), chunks=())
        check = gemini_reply([{"n": 1, "verdict": "true"}], queries=(), chunks=())
        r = self.L.generate_batch(self.settings, caller=self.caller(gen, check, check), now=self.now)
        self.assertFalse(r["ok"])
        self.assertIn("from memory", r["message"])
        self.assertIn("did not use Google Search", self.prompts[2])
        self.assertEqual(self.L.load_bank()["items"], [])

    def test_unsearched_draft_is_kept_once_the_fact_check_searched(self):
        gen = gemini_reply([FACT_A], queries=(), chunks=())
        check = gemini_reply([{"n": 1, "verdict": "true", "source": "ontario.ca"}])
        r = self.L.generate_batch(self.settings, caller=self.caller(gen, check), now=self.now)
        self.assertTrue(r["ok"], r)
        self.assertEqual(self.L.load_bank()["items"][0]["source"], "ontario.ca")
        self.assertIn('search: "Lake of Bays Steamers arrive"', self.prompts[1])

    def test_unsearched_draft_without_fact_check_is_dropped(self):
        s = dict(self.settings, verify=False)
        gen = gemini_reply([FACT_A], queries=(), chunks=())
        r = self.L.generate_batch(s, caller=self.caller(gen), now=self.now)
        self.assertFalse(r["ok"])
        self.assertEqual(self.L.load_bank()["items"], [])

    def test_fact_check_retries_an_unsearched_group(self):
        gen = gemini_reply([FACT_A])
        lazy = gemini_reply([{"n": 1, "verdict": "true"}], queries=(), chunks=())
        good = gemini_reply([{"n": 1, "verdict": "true", "source": "ontario.ca"}])
        r = self.L.generate_batch(self.settings, caller=self.caller(gen, lazy, good), now=self.now)
        self.assertTrue(r["ok"], r)
        self.assertEqual(len(self.L.load_bank()["items"]), 1)

    def test_fact_check_runs_in_small_groups(self):
        texts = ["Common loons nest along the quiet northern bays every summer season.",
                 "Thousands of ice fishing huts dot the frozen surface each February.",
                 "Two wooden steamships sank near the narrows during an 1890s storm.",
                 "More than forty islands carry cottages built before the Second World War.",
                 "Retreating glaciers carved the basin roughly twelve thousand years ago.",
                 "Spawning whitefish crowd the shallow shoals late every autumn.",
                 "A winter carnival with snow sculptures has run in town since 1960."]
        facts = [dict(FACT_A, headline=f"H{i}", text=t) for i, t in enumerate(texts)]
        gen = gemini_reply(facts)
        g1 = gemini_reply([{"n": n, "verdict": "true"} for n in range(1, 6)])
        g2 = gemini_reply([{"n": 1, "verdict": "true"}, {"n": 2, "verdict": "false"}])
        r = self.L.generate_batch(self.settings, caller=self.caller(gen, g1, g2), now=self.now)
        self.assertTrue(r["ok"], r)
        self.assertEqual(len(self.L.load_bank()["items"]), 6)
        self.assertEqual(len(self.prompts), 3)

    def test_without_verify_needs_grounding_support(self):
        s = dict(self.settings, verify=False)
        gen = gemini_reply([FACT_A, FACT_B],
                           supports=[(FACT_A["text"][:60], [0])])
        r = self.L.generate_batch(s, caller=self.caller(gen), now=self.now)
        self.assertTrue(r["ok"])
        kept = self.L.load_bank()["items"]
        self.assertEqual([it["headline"] for it in kept], ["Steamers arrive"])

    def test_malformed_items_are_rejected(self):
        bad = [
            {"kind": "quiz", "category": "history", "question": "Two right answers here?",
             "choices": ["A", "A"], "answer": 0},
            {"kind": "quiz", "category": "history", "question": "Answer out of range?",
             "choices": ["A", "B", "C"], "answer": 5},
            {"kind": "fact", "category": "astrology", "text": "Unknown category should be dropped here."},
            {"kind": "fact", "category": "history", "text": "short"},
        ]
        self.assertEqual([self.L.validate_item(b) for b in bad], [None] * 4)

    def test_duplicates_and_deleted_items_do_not_return(self):
        check = gemini_reply([{"n": 1, "verdict": "true"}])
        self.L.generate_batch(self.settings, caller=self.caller(gemini_reply([FACT_A]), check), now=self.now)
        item = self.L.load_bank()["items"][0]
        self.assertTrue(self.L.delete_item(item["id"]))
        near_copy = dict(FACT_A, text=FACT_A["text"].replace("1877,", "1877 -"))
        r = self.L.generate_batch(self.settings, caller=self.caller(gemini_reply([near_copy])),
                                  now=self.now + 7200)
        self.assertEqual(self.L.load_bank()["items"], [])
        self.assertEqual(r.get("kept", 0), 0)

    def test_new_lake_starts_a_new_library(self):
        check = gemini_reply([{"n": 1, "verdict": "true"}])
        self.L.generate_batch(self.settings, caller=self.caller(gemini_reply([FACT_A]), check), now=self.now)
        other = dict(self.settings, lake_name="Lake Muskoka")
        bank = self.L.bank_for_lake(self.L.load_bank(), other)
        self.assertEqual(bank["items"], [])
        self.assertTrue(self.L.needs_refill(other, bank, now=self.now + 60)[0])

    # ---------------- cost and caps ----------------

    def test_usage_is_metered_from_token_counts(self):
        s = dict(self.settings, model="gemini-3.8-flash", free_searches=False)
        meta = {"input": 4000, "output": 1000, "thinking": 1000, "search_queries": 2,
                "search_prompts": 1}
        cost = self.L.record_usage(s, meta, now=self.now)
        # 4000*1.50/1M + 2000*7.50/1M + 2*14/1000
        self.assertAlmostEqual(cost, 0.006 + 0.015 + 0.028, places=6)
        u = self.L.load_usage()
        self.assertEqual(u["total"]["thinking"], 1000)
        self.assertAlmostEqual(u["days"][self.L.today(self.now)]["cost"], cost, places=6)

    def test_free_search_allowance(self):
        s = dict(self.settings, model="gemini-3.8-flash")
        p = self.L.pricing(s)
        usage = self.L.load_usage()
        usage["months"][self.L.month(self.now)] = dict(self.L._empty_bucket(), search_queries=4999)
        self.assertEqual(self.L.billable_searches(p, usage, 3, 1, now=self.now), 2)

    def test_daily_cap_blocks_calls(self):
        s = dict(self.settings, daily_limit_usd=0.05)
        self.L.record_usage(s, {"input": 0, "output": 0, "thinking": 0,
                                "search_queries": 0, "search_prompts": 0}, now=self.now)
        with open(self.L.USAGE_FILE) as f:
            u = json.load(f)
        u["days"][self.L.today(self.now)]["cost"] = 0.049
        with open(self.L.USAGE_FILE, "w") as f:
            json.dump(u, f)
        called = []
        r = self.L.generate_batch(s, caller=lambda p: called.append(p), now=self.now)
        self.assertFalse(r["ok"])
        self.assertIn("daily limit", r["message"])
        self.assertEqual(called, [])

    def test_lifetime_cap(self):
        s = dict(self.settings, daily_limit_usd=0, total_limit_usd=1.0)
        u = self.L.load_usage()
        u["total"]["cost"] = 0.999
        self.L._write_json(self.L.USAGE_FILE, u)
        ok, why = self.L.can_spend(s, 0.01, now=self.now)
        self.assertFalse(ok)
        self.assertIn("lifetime", why)
        self.assertTrue(self.L.can_spend(dict(s, total_limit_usd=0), 0.01, now=self.now)[0])

    # ---------------- library policy ----------------

    def test_builds_library_then_refreshes_monthly(self):
        s = dict(self.settings, library_size=3, refresh_days=30, min_refill_minutes=10)
        bank = {"items": [], "batches": [], "deleted": []}
        self.assertTrue(self.L.needs_refill(s, bank, now=self.now)[0])
        bank["batches"].append({"at": self.now, "day": self.L.today(self.now), "kept": 2})
        bank["items"] = [{"id": "a"}, {"id": "b"}]
        self.assertFalse(self.L.needs_refill(s, bank, now=self.now + 300)[0])
        self.assertTrue(self.L.needs_refill(s, bank, now=self.now + 700)[0])
        bank["items"].append({"id": "c"})
        self.assertFalse(self.L.needs_refill(s, bank, now=self.now + 700)[0])
        self.assertFalse(self.L.needs_refill(s, bank, now=self.now + 29 * 86400)[0])
        self.assertTrue(self.L.needs_refill(s, bank, now=self.now + 30 * 86400)[0])
        self.assertFalse(self.L.needs_refill(dict(s, refresh_days=0), bank, now=self.now + 400 * 86400)[0])

    def test_rotation_prefers_least_shown(self):
        s = dict(self.settings, quiz_percent=0)
        bank = {"items": [
            {"id": "a", "kind": "fact", "shows": 2, "last_shown": 5},
            {"id": "b", "kind": "fact", "shows": 0, "last_shown": 0},
            {"id": "c", "kind": "fact", "shows": 1, "last_shown": 1},
        ]}
        self.assertEqual(self.L.choose_next(bank, s, rng=random.Random(1))["id"], "b")
        self.assertEqual(self.L.choose_next(bank, s, rng=random.Random(1), last_id="b")["id"], "c")

    # ---------------- parsing + rendering ----------------

    def test_parse_response_counts_search_input_and_skips_thoughts(self):
        data = gemini_reply([FACT_A])
        data["candidates"][0]["content"]["parts"].insert(0, {"text": "thinking...", "thought": True})
        text, ground, meta = self.L.parse_response(data)
        self.assertNotIn("thinking...", text)
        self.assertEqual(meta["input"], 4000)
        self.assertEqual(meta["search_queries"], 1)
        self.assertEqual(self.L.extract_json_array(text)[0]["headline"], "Steamers arrive")

    def test_api_key_goes_in_a_header_not_the_url(self):
        seen = {}

        class Resp:
            def __enter__(self):
                return self

            def __exit__(self, *a):
                return False

            def read(self):
                return json.dumps(gemini_reply([])).encode()

        def opener(req, timeout):
            seen["url"], seen["key"] = req.full_url, req.get_header("X-goog-api-key")
            return Resp()
        self.L.call_gemini(self.settings, "hi", key="SECRET123", opener=opener)
        self.assertNotIn("SECRET123", seen["url"])
        self.assertEqual(seen["key"], "SECRET123")
        self.assertIn("gemini-3.8-flash:generateContent", seen["url"])

    def test_cards_render_at_the_box_size(self):
        try:
            import PIL  # noqa: F401
        except ImportError:
            self.skipTest("Pillow not installed")
        for w, h in ((1100, 420), (420, 700), (300, 120), (2400, 300)):
            for item, stage in ((FACT_A, "show"), (QUIZ, "show"), (QUIZ, "answer")):
                img = self.L.render_card(item, w, h, self.settings, stage)
                self.assertEqual(img.size, (w, h))
                self.assertEqual(img.mode, "RGBA")

    def test_key_test_reports_missing_search(self):
        r = self.L.test_key(self.settings, caller=self.caller(gemini_reply([], queries=(), chunks=())))
        self.assertFalse(r["ok"])
        self.assertIn("billing", r["message"])
        r = self.L.test_key(self.settings, caller=self.caller(gemini_reply([{"headline": "x"}])))
        self.assertTrue(r["ok"], r)

    def test_quiz_countdown_is_drawn_bottom_right(self):
        try:
            import PIL  # noqa: F401
        except ImportError:
            self.skipTest("Pillow not installed")
        plain = self.L.render_card(QUIZ, 1100, 420, self.settings)
        timed = self.L.render_card(QUIZ, 1100, 420, self.settings, countdown=(12, 20))
        self.assertNotEqual(plain.tobytes(), timed.tobytes())
        self.assertEqual(plain.crop((0, 0, 900, 420)).tobytes(), timed.crop((0, 0, 900, 420)).tobytes())
        # never on the answer or on a fact
        self.assertEqual(self.L.render_card(QUIZ, 1100, 420, self.settings, "answer").tobytes(),
                         self.L.render_card(QUIZ, 1100, 420, self.settings, "answer", countdown=(3, 20)).tobytes())

    def test_settings_are_clamped(self):
        s = self.L.sanitize_settings({"model": "evil/../model", "daily_limit_usd": -5,
                                      "categories": ["nope"], "show_seconds": 1})
        self.assertEqual(s["model"], self.L.DEFAULT_MODEL)
        self.assertEqual(s["daily_limit_usd"], 0)
        self.assertEqual(s["categories"], list(self.L.CATEGORIES))
        self.assertEqual(s["show_seconds"], 10)


if __name__ == "__main__":
    unittest.main()
