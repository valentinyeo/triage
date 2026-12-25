import json
import os
import sys
import unittest
from datetime import date, datetime, timezone
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import collect
import combine
import judge_main
import prio
import profile

NOW = datetime(2026, 12, 2, 12, tzinfo=timezone.utc)
TODAY = date(2026, 12, 2)
FLOOR = 1796000000.0
TEST_PROFILE = {
    "accounts": ["alex@acme.example"],
    "owner_name": "Alex",
    "owner_full_name": "Alex Rivera",
    "my_names": ["Alex", "Alex Rivera"],
    "my_slack_ids": ["U0OWNER0001"],
    "mine_projects": ["acme"],
    "vip_pattern": r"\b(?:growth bot|dana chen)\b",
    "context": "Inbox ranking for Alex.",
    "tags": {"Acme": "Acme work", "Other": "Everything else"},
}


def slack_hit(ts, sender, text, bot_id="", user="U0OTHER", root=None):
    channel = {"channel": "C0GROWTH", "name": "growth", "workspace": "acme"}
    stamp = datetime.fromtimestamp(float(ts), timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    link = f"https://acme.slack.com/archives/C0GROWTH/p{ts.replace('.', '')}"
    if root:
        link += f"?thread_ts={root}"
    return {
        "channel": channel,
        "kind": "channel",
        "sender": sender,
        "text": text,
        "permalink": link,
        "time_utc": stamp,
        "message": {"ts": ts, "thread_ts": root or "", "user": user, "bot_id": bot_id, "text": text},
    }


class BotPostsTest(unittest.TestCase):
    def setUp(self):
        self.patcher = mock.patch.object(profile, "load_profile", lambda path=None: dict(TEST_PROFILE))
        self.patcher.start()
        self.addCleanup(self.patcher.stop)

    def test_growth_bot_never_labeled_person_waiting_and_drops_to_fyi(self):
        raw = {
            "category": {"value": "person_waiting", "probs": {"person_waiting": 0.65, "notification": 0.25, "meeting": 0.1}},
            "needs_reply": {"p": 0.85},
            "urgency": {"probs": [0.0, 0.1, 0.2, 0.5, 0.2]},
            "real_person": {"p": 0.08},
            "money_or_deadline": {"p": 0.1},
            "security": {"p": 0.0},
            "client": {"p": 0.8},
            "noise": {"p": 0.2},
        }
        cleaned = judge_main.normalize_bot_answers(raw, "Acme Growth Bot", {"is_bot": True})
        self.assertEqual(cleaned["category"]["value"], "notification")
        self.assertEqual(cleaned["needs_reply"]["p"], 0.0)
        self.assertLessEqual(cleaned["real_person"]["p"], 0.1)
        label = judge_main.why(cleaned)
        self.assertNotIn("person waiting", label)
        self.assertNotIn("waiting on you", label)
        self.assertLess(combine.score(cleaned), 35.0)

    def test_low_real_person_without_bot_name_blocks_person_waiting(self):
        raw = {
            "category": {"value": "person_waiting", "probs": {"person_waiting": 0.55, "product_alert": 0.35, "notification": 0.1}},
            "needs_reply": {"p": 0.7},
            "urgency": {"probs": [0.0, 0.1, 0.4, 0.4, 0.1]},
            "real_person": {"p": 0.12},
            "money_or_deadline": {"p": 0.05},
            "security": {"p": 0.0},
            "client": {"p": 0.5},
            "noise": {"p": 0.1},
        }
        cleaned = judge_main.normalize_bot_answers(raw, "Daily Digest Automator", {})
        self.assertEqual(cleaned["category"]["value"], "product_alert")
        self.assertEqual(cleaned["needs_reply"]["p"], 0.0)
        self.assertLess(combine.score(cleaned), 35.0)

    def test_payment_and_security_bot_alerts_stay_high_without_person_waiting(self):
        billing = {
            "category": {"value": "person_waiting", "probs": {"person_waiting": 0.5, "money": 0.45, "notification": 0.05}},
            "needs_reply": {"p": 0.8},
            "urgency": {"probs": [0.0, 0.0, 0.0, 0.1, 0.9]},
            "real_person": {"p": 0.05},
            "money_or_deadline": {"p": 0.95},
            "security": {"p": 0.0},
            "client": {"p": 0.85},
            "noise": {"p": 0.05},
        }
        cleaned = judge_main.normalize_bot_answers(billing, "Billing Bot", {"is_bot": True})
        self.assertEqual(cleaned["category"]["value"], "money")
        self.assertNotIn("person waiting", judge_main.why(cleaned))
        self.assertNotIn("waiting on you", judge_main.why(cleaned))
        self.assertGreaterEqual(combine.score(cleaned), 35.0)

    def test_slack_mine_sets_is_bot_for_bot_id_and_clears_when_human_replies(self):
        bot_only = [slack_hit("1796200000.000100", "Release Notifier", "Deploy finished", bot_id="B0123", user="")]
        with mock.patch.object(collect, "run", lambda args: json.dumps(bot_only)), \
                mock.patch.object(collect, "muted_channels", lambda: set()):
            out = collect.slack_mine("acme", FLOOR)
        self.assertTrue(out["C0GROWTH-1796200000.000100"]["is_bot"])

        human_followup = [
            slack_hit("1796200000.000100", "Acme Growth Bot", "Meeting summary", bot_id="B0123", user=""),
            slack_hit("1796200100.000200", "Dana Chen", "Can you review this?", root="1796200000.000100", user="U0DANA"),
        ]
        with mock.patch.object(collect, "run", lambda args: json.dumps(human_followup)), \
                mock.patch.object(collect, "muted_channels", lambda: set()):
            out = collect.slack_mine("acme", FLOOR)
        self.assertFalse(out["C0GROWTH-1796200000.000100"]["is_bot"])

    def test_human_message_stays_person_waiting(self):
        raw = {
            "category": {"value": "person_waiting", "probs": {"person_waiting": 0.9, "notification": 0.1}},
            "needs_reply": {"p": 0.9},
            "urgency": {"probs": [0.0, 0.0, 0.2, 0.5, 0.3]},
            "real_person": {"p": 0.95},
            "money_or_deadline": {"p": 0.1},
            "security": {"p": 0.0},
            "client": {"p": 0.8},
            "noise": {"p": 0.05},
        }
        cleaned = judge_main.normalize_bot_answers(raw, "Dana Chen", {"is_bot": False})
        self.assertEqual(cleaned["category"]["value"], "person_waiting")
        self.assertEqual(cleaned["needs_reply"]["p"], 0.9)
        self.assertIn("person waiting", judge_main.why(cleaned))
        self.assertIn("waiting on you", judge_main.why(cleaned))

    def test_prio_never_pins_bot_as_vip_or_reply_to_me(self):
        row = {
            "id": "acme/C0GROWTH-1",
            "source": "slack",
            "account": "acme",
            "thread_id": "C0GROWTH-1",
            "subject": "dm:Growth Bot",
            "from": "Growth Bot",
            "is_bot": True,
            "turn": "me",
            "reply_to_me": True,
            "last_message_at": "2026-12-02T11:00:00Z",
            "text": "Weekly summary",
        }
        judged = {"u": 2, "i": 3, "mine": 0.2, "act": 0.7, "owes": 0.0, "know": 0.5, "resolved": 0.0, "tag": "Acme"}
        out = prio.build([row], {row["id"]: judged}, NOW, TODAY)[0]
        self.assertIsNone(out["vip"])
        self.assertLess(out["u"], 4)


if __name__ == "__main__":
    unittest.main()
