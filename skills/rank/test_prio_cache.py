import datetime
import io
import json
import os
import sys
import tempfile
import time
import unittest
from contextlib import redirect_stderr
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import prio_jev

ACCOUNTS = ["one@example.com", "two@example.com"]
TODAY = datetime.datetime.now().astimezone().date()
REAL_DATETIME = datetime.datetime


class Tomorrow(REAL_DATETIME):
    @classmethod
    def now(cls, tz=None):
        return REAL_DATETIME.now(tz) + datetime.timedelta(days=1)


def answer():
    probs = [0.0, 0.0, 0.1, 0.2, 0.7]
    return {"u": {"probs": list(probs)}, "i": {"probs": list(probs)}, "mine": {"p": 0.9}, "own_promise": {"p": 0.9},
            "last_promise": {"p": 0.1}, "owes": {"p": 0.9}, "act": {"p": 0.9}, "know": {"p": 0.5},
            "tag": {"value": "Work"}, "due": {"value": "today"}}


def row(thread_id="m1", **extra):
    data = {"id": f"mail/one@example.com/{thread_id}", "source": "mail", "subject": "Invoice", "from": "billing@example.com",
            "why": "asks for payment", "quote": "please pay", "last_message_at": "2026-01-02T09:00:00Z", "due": None,
            "promise": "today", "turn": "me", "account": "one@example.com", "thread_id": thread_id,
            "text": [{"from": "billing@example.com", "text": "please pay"}]}
    data.update(extra)
    return data


def deadline(account):
    return {"account": account, "error": None, "items": [{"thread_id": "d1", "subject": "Invoice " + account, "from": "billing@example.com",
                                                          "unread": False, "archived": False, "last_message_at": "2026-01-02T09:00:00Z",
                                                          "due": None, "promise": "today", "owes": 0.9,
                                                          "text": [{"from": "billing@example.com", "sent": "2026-01-02T09:00", "text": "please pay"}]}]}


class FakeClient:
    def __init__(self, calls, bodies, failing):
        self.calls = calls
        self.bodies = bodies
        self.failing = tuple(failing)

    def threads(self, account, labels, limit, start_date=None, pages=1):
        self.calls.append(account)
        if account in self.failing:
            raise prio_jev.superhuman.SuperhumanError("login expired for " + account)
        return [{"thread_id": "d1", "subject": "Invoice", "participants": ["billing@example.com"], "labels": list(labels),
                 "last_message_at": "2026-01-02T09:00:00Z"}]

    def thread(self, account, thread_id, messages=4):
        return {"labels": ["SENT"],
                "messages": [{"from": "billing@example.com", "sent_at": "2026-01-02T09:00:00Z", "body": self.bodies.get(thread_id, "please pay")}]}


class PrioCacheTest(unittest.TestCase):
    def setUp(self):
        holder = tempfile.TemporaryDirectory()
        self.addCleanup(holder.cleanup)
        self.root = holder.name
        self.folder = os.path.join(self.root, "run")
        os.makedirs(self.folder)
        self.deadlines_cache = os.path.join(self.root, "deadlines-cache.json")
        self.judge_cache = os.path.join(self.root, "judge-cache.json")
        self.swept = []
        self.judged = []
        self.bodies = {}
        self.failing = []
        self.rows = [row("m1"), row("m2")]
        patches = [mock.patch.object(prio_jev, "BODY_CACHE", os.path.join(self.root, "body-cache.json")),
                   mock.patch.object(prio_jev, "DEADLINES_CACHE", self.deadlines_cache),
                   mock.patch.object(prio_jev, "JUDGE_CACHE", self.judge_cache),
                   mock.patch.object(prio_jev, "DEADLINES_TTL", 3600),
                   mock.patch.object(prio_jev, "_bodies", {}),
                   mock.patch.object(prio_jev.identities, "accounts", lambda: list(ACCOUNTS)),
                   mock.patch.object(prio_jev.identities, "my_emails", lambda: set(ACCOUNTS)),
                   mock.patch.object(prio_jev.prio, "items", lambda folder: list(self.rows)),
                   mock.patch.object(prio_jev.superhuman, "Client", lambda: FakeClient(self.swept, self.bodies, self.failing)),
                   mock.patch.object(prio_jev.jev, "decide_all", self.decide_all),
                   mock.patch.object(prio_jev.jev, "LOG", None)]
        for item in patches:
            item.start()
            self.addCleanup(item.stop)

    def decide_all(self, states, questions):
        if "u" not in questions:
            return [{"owes": {"p": 0.9}, "due": {"value": "today"}} for _ in states]
        self.judged.append(len(states))
        return [answer() for _ in states]

    def run_prio(self, patches=()):
        out = io.StringIO()
        with redirect_stderr(out), mock.patch.object(sys, "argv", ["prio_jev.py", self.folder]):
            for item in patches:
                item.start()
            try:
                prio_jev.main()
            finally:
                for item in patches:
                    item.stop()
        return out.getvalue()

    def read(self, path):
        with open(path) as handle:
            return json.load(handle)

    def write(self, path, data):
        with open(path, "w") as handle:
            json.dump(data, handle)

    def deadline_file(self, account):
        stem = "".join(c if c.isalnum() else "-" for c in account.lower()) + "-"
        return os.path.join(self.folder, f"deadlines-{stem}.json")

    def seed_deadlines(self, swept_at=None, day=None, accounts=None):
        self.write(self.deadlines_cache, {"swept_at": time.time() - 60 if swept_at is None else swept_at,
                                          "today": (day or TODAY).isoformat(),
                                          "accounts": {a: deadline(a) for a in ACCOUNTS} if accounts is None else accounts})

    def test_fresh_deadline_cache_skips_sweep_and_writes_the_same_files(self):
        self.seed_deadlines()
        log = self.run_prio()
        self.assertEqual(self.swept, [])
        self.assertEqual(self.read(self.deadline_file("one@example.com")), deadline("one@example.com"))
        self.assertEqual(self.read(self.deadline_file("two@example.com")), deadline("two@example.com"))
        self.assertIn("deadlines cached 2", log)

    def test_sweep_writes_every_account_and_saves_the_cache_atomically(self):
        log = self.run_prio()
        self.assertEqual(sorted(self.swept), sorted(ACCOUNTS * 2))
        self.assertIn("deadlines swept 2", log)
        array = self.read(self.deadlines_cache)
        self.assertEqual(array["today"], TODAY.isoformat())
        self.assertAlmostEqual(array["swept_at"], time.time(), delta=120)
        self.assertEqual(sorted(array["accounts"]), sorted(ACCOUNTS))
        self.assertIsNone(array["accounts"]["one@example.com"]["error"])
        self.assertEqual(self.read(self.deadline_file("one@example.com"))["items"][0]["thread_id"], "d1")
        self.assertEqual([p for p in os.listdir(self.root) if p.endswith(".tmp")], [])

    def test_stale_deadline_cache_sweeps_again(self):
        self.seed_deadlines(swept_at=time.time() - 7200)
        log = self.run_prio()
        self.assertNotEqual(self.swept, [])
        self.assertIn("deadlines swept 2", log)

    def test_deadline_cache_from_another_day_sweeps_again(self):
        self.seed_deadlines(day=TODAY - datetime.timedelta(days=1))
        log = self.run_prio()
        self.assertNotEqual(self.swept, [])
        self.assertIn("deadlines swept 2", log)
        self.assertEqual(self.read(self.deadlines_cache)["today"], TODAY.isoformat())

    def test_deadline_cache_missing_an_account_sweeps_again(self):
        self.seed_deadlines(accounts={"one@example.com": deadline("one@example.com")})
        log = self.run_prio()
        self.assertNotEqual(self.swept, [])
        self.assertIn("deadlines swept 2", log)

    def test_deadline_cache_with_a_previous_error_sweeps_again(self):
        accounts = {a: deadline(a) for a in ACCOUNTS}
        accounts["two@example.com"] = {"account": "two@example.com", "error": "login expired", "items": []}
        self.seed_deadlines(accounts=accounts)
        log = self.run_prio()
        self.assertNotEqual(self.swept, [])
        self.assertIn("deadlines swept 2", log)

    def test_failed_account_is_written_but_never_cached(self):
        self.failing = ["two@example.com"]
        self.run_prio()
        self.assertEqual(self.read(self.deadline_file("two@example.com"))["error"], "login expired for two@example.com")
        self.assertEqual(sorted(self.read(self.deadlines_cache)["accounts"]), ["one@example.com"])
        self.swept.clear()
        log = self.run_prio()
        self.assertNotEqual(self.swept, [])
        self.assertIn("deadlines swept 2", log)

    def test_unchanged_rows_are_not_sent_to_jev_twice(self):
        self.run_prio()
        first = os.path.join(self.folder, "prio-judge-0.txt")
        with open(first) as handle:
            before = handle.read()
        log = self.run_prio()
        self.assertEqual(self.judged, [2])
        self.assertIn("priorities 2 (0 fresh, 2 cached)", log)
        with open(first) as handle:
            self.assertEqual(handle.read(), before)
        self.assertEqual(len(self.read(self.judge_cache)), 2)

    def test_a_newer_message_judges_only_that_thread(self):
        self.run_prio()
        self.rows[0]["last_message_at"] = "2026-01-03T09:00:00Z"
        log = self.run_prio()
        self.assertEqual(self.judged, [2, 1])
        self.assertIn("priorities 2 (1 fresh, 1 cached)", log)
        self.assertEqual(len(self.read(os.path.join(self.folder, "prio-judge-0.txt"))["items"]), 2)

    def test_changed_body_judges_only_that_thread(self):
        self.run_prio()
        prio_jev._bodies.clear()
        self.bodies["m1"] = "please pay by Friday or we pause the account"
        log = self.run_prio()
        self.assertEqual(self.judged, [2, 1])
        self.assertIn("priorities 2 (1 fresh, 1 cached)", log)

    def test_changed_turn_judges_only_that_thread(self):
        self.run_prio()
        self.rows[0]["turn"] = "them"
        log = self.run_prio()
        self.assertEqual(self.judged, [2, 1])
        self.assertIn("priorities 2 (1 fresh, 1 cached)", log)

    def test_the_next_calendar_day_judges_every_thread(self):
        self.run_prio()
        log = self.run_prio([mock.patch.object(prio_jev.datetime, "datetime", Tomorrow)])
        self.assertEqual(self.judged, [2, 2])
        self.assertIn("priorities 2 (2 fresh, 0 cached)", log)

    def test_judge_cache_is_pruned_to_the_current_rows(self):
        self.run_prio()
        self.rows = self.rows[:1]
        log = self.run_prio()
        self.assertEqual(self.judged, [2])
        self.assertIn("priorities 1 (0 fresh, 1 cached)", log)
        self.assertEqual(len(self.read(self.judge_cache)), 1)


if __name__ == "__main__":
    unittest.main()
