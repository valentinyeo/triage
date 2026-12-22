import json
import os
import sys
import tempfile
import unittest
from datetime import date
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import judge_main
import meeting_notes
import prio_jev
import profile
import superhuman

ACCOUNT = "alex@acme.example"
NOTES = "gemini-notes@google.com"
TASKS_SUBJECT = "Notes from “Growth Weekly Planning”"
OK = {"category": {"value": "person_waiting", "probs": {"person_waiting": 0.8, "notification": 0.2}},
      "needs_reply": {"p": 0.9}, "urgency": {"probs": [0.0, 0.1, 0.2, 0.3, 0.4]}, "real_person": {"p": 0.9},
      "money_or_deadline": {"p": 0.1}, "security": {"p": 0.0}, "client": {"p": 0.7}, "noise": {"p": 0.0}}
TEST_PROFILE = dict(
    profile.DEFAULT_PROFILE,
    accounts=[ACCOUNT],
    owner_name="Alex",
    owner_full_name="Alex Morgan",
    my_names=["Alex Morgan", "Alex"],
)


def others(count):
    return " ".join(f"[Owner{index}] Task {index}: handle item {index}." for index in range(count))


def dan_body():
    return ("Notes from “Growth Weekly Planning”\n"
            " Quick Notes\n"
            " Post-Black Friday and Influencer Performance Dan reported weekly purchases fell.\n"
            " Suggested next steps\n"
            f" {others(13)} [Dan Brooks] Invite Alex: Invite Alex to the meeting on pricing alignment.\n"
            " Notes by Gemini\n"
            " Is the content of this email helpful?\n"
            " Google LLC, 1600 Ampitheatre Parkway, Mountain View, CA 94043, USA\n")


def owner_body():
    return ("Notes from “Growth Checkout”\n"
            " Quick Notes\n"
            " The team reviewed the new checkout flow.\n"
            " Suggested next steps\n"
            " [Alex Morgan] Review checkout test: Confirm the new checkout flow works on mobile. "
            "[Alice Carter] Propose Pricing Strategy: Post thoughts on the pricing plan. "
            "[Alex] Reply to Alice: Answer the pricing question by Friday.\n"
            " Notes by Gemini\n"
            " Google LLC, 1600 Ampitheatre Parkway, Mountain View, CA 94043, USA\n")


def bullet_body():
    return ("Notes from “Stand up”\n"
            " Action items\n"
            "- Alex Morgan will update the doc\n"
            "- Dan will invite Alex to the offsite\n"
            "Alex to send the deck to Alice\n"
            " Notes by Gemini\n")


class ProfileTestCase(unittest.TestCase):
    def setUp(self):
        patcher = mock.patch.object(profile, "load_profile", lambda path=None: dict(TEST_PROFILE))
        patcher.start()
        self.addCleanup(patcher.stop)


class Detection(ProfileTestCase):
    def test_gemini_address_is_meeting_notes(self):
        self.assertTrue(meeting_notes.is_meeting_notes(NOTES, "Notes from “Growth Weekly Planning”"))
        self.assertTrue(meeting_notes.is_meeting_notes("Gemini Notes <Gemini-Notes@google.com>", "anything"))
        self.assertTrue(meeting_notes.is_meeting_notes("meeting-notes@google.com", "Notes: weekly sync"))

    def test_other_senders_are_not_meeting_notes(self):
        self.assertFalse(meeting_notes.is_meeting_notes("alice@acme.example", "Notes from “Growth Weekly Planning”"))
        self.assertFalse(meeting_notes.is_meeting_notes("alice@acme.example", "Notes: invoice"))
        self.assertFalse(meeting_notes.is_meeting_notes("", None))


class Sections(ProfileTestCase):
    def test_section_stops_at_the_footer(self):
        lines = meeting_notes.next_steps_section(owner_body())
        self.assertEqual(len(lines), 1)
        self.assertIn("[Alex Morgan]", lines[0])
        self.assertNotIn("Google LLC", lines[0])
        self.assertNotIn("Notes by Gemini", " ".join(lines))

    def test_no_section_returns_empty(self):
        self.assertEqual(meeting_notes.next_steps_section("Quick Notes\n nothing to do here.\n"), [])
        self.assertEqual(meeting_notes.next_steps_section(""), [])


class OwnerTasks(ProfileTestCase):
    def test_task_for_another_owner_that_names_owner_is_ignored(self):
        self.assertEqual(meeting_notes.valentin_tasks(dan_body()), [])

    def test_only_owner_items_survive(self):
        self.assertEqual(meeting_notes.valentin_tasks(owner_body()), [
            "Review checkout test: Confirm the new checkout flow works on mobile",
            "Reply to Alice: Answer the pricing question by Friday",
        ])

    def test_unbracketed_bullets_keep_actor_and_drop_others(self):
        self.assertEqual(meeting_notes.valentin_tasks(bullet_body()), ["update the doc", "send the deck to Alice"])

    def test_body_without_a_section_has_no_tasks(self):
        self.assertEqual(meeting_notes.valentin_tasks("Notes from “Sync”\n Quick Notes\n nothing assigned.\n"), [])

    def test_format_leads_with_the_tasks(self):
        text = meeting_notes.format_tasks(TASKS_SUBJECT, ["Review checkout test: Confirm the flow"])
        self.assertTrue(text.startswith(f"Your meeting tasks from {TASKS_SUBJECT}:\n"))
        self.assertIn("- Review checkout test: Confirm the flow", text)

    def test_ignored_answers_are_pure_noise(self):
        answers = meeting_notes.ignored_answers()
        self.assertEqual(answers["noise"]["p"], 1.0)
        self.assertEqual(answers["category"]["value"], "notification")
        self.assertEqual(answers["needs_reply"]["p"], 0.0)
        expected = {"category", "needs_reply", "urgency", "real_person", "money_or_deadline", "security", "client", "noise"}
        self.assertEqual(set(answers), expected)


class FakeClient:
    def __init__(self, threads, bodies=None, fail=()):
        self.rows = threads
        self.bodies = bodies or {}
        self.fail = set(fail)
        self.fetched = []
        self.thread_calls = []

    def threads(self, account, labels, limit, start_date=None, pages=1):
        return list(self.rows)

    def thread(self, account, thread_id, messages=4):
        self.thread_calls.append(thread_id)
        if thread_id in self.fail:
            raise superhuman.SuperhumanError("get_thread failed")
        return {"messages": [{"from": NOTES, "sent_at": "2026-12-07T10:00:00Z", "body": self.bodies.get(thread_id, "")}]}


def row(thread_id, subject, sender):
    return {"thread_id": thread_id, "subject": subject, "snippet": "<div>Short preview of the meeting</div>",
            "participants": [ACCOUNT, sender], "labels": ["INBOX", "UNREAD"], "message_count": 1,
            "last_message_at": "2026-12-07T10:27:55Z"}


class JudgeMail(ProfileTestCase):
    def run_mail(self, threads, bodies=None, fail=()):
        client = FakeClient(threads, bodies, fail)
        seen = []

        def decide(states, questions):
            seen.extend(states)
            return [dict(OK) for _ in states]

        out = os.path.join(tempfile.mkdtemp(), "mail.json")
        with mock.patch.object(judge_main.superhuman, "Client", return_value=client), \
                mock.patch.object(judge_main.jev, "decide_all", decide):
            judge_main.mail(ACCOUNT, out, 20)
        with open(out) as handle:
            return json.load(handle), seen, client

    def test_notes_without_owner_tasks_never_reaches_jev(self):
        data, seen, _ = self.run_mail([row("t-dan", TASKS_SUBJECT, NOTES)], {"t-dan": dan_body()})
        self.assertEqual(len(data["items"]), 1)
        item = data["items"][0]
        self.assertEqual(seen, [])
        self.assertEqual(item["answers"]["noise"]["p"], 1.0)
        self.assertEqual(item["why"], "meeting notes (no tasks for you)")

    def test_notes_with_owner_tasks_reach_jev_with_the_tasks_first(self):
        data, seen, _ = self.run_mail([row("t-owner", "Notes from “Growth Checkout”", NOTES)],
                                      {"t-owner": owner_body()})
        self.assertEqual(len(seen), 1)
        snippet = seen[0]["snippet"]
        self.assertTrue(snippet.startswith("Your meeting tasks from Notes from “Growth Checkout”:\n"))
        self.assertIn("- Review checkout test: Confirm the new checkout flow works on mobile", snippet)
        self.assertNotIn("Alice Carter", snippet)
        self.assertEqual(len(data["items"]), 1)
        self.assertEqual(data["items"][0]["answers"], OK)

    def test_notes_and_a_normal_thread_keep_their_own_answers(self):
        data, seen, _ = self.run_mail(
            [row("t-dan", TASKS_SUBJECT, NOTES), row("t-normal", "Invoice for November", "carol@books.example")],
            {"t-dan": dan_body()})
        self.assertEqual(len(seen), 1)
        self.assertEqual(seen[0]["subject"], "Invoice for November")
        self.assertEqual([item["thread_id"] for item in data["items"]], ["t-dan", "t-normal"])
        self.assertEqual(data["items"][0]["why"], "meeting notes (no tasks for you)")

    def test_thread_fetch_error_falls_back_to_the_snippet(self):
        data, seen, _ = self.run_mail([row("t-broken", TASKS_SUBJECT, NOTES)], fail={"t-broken"})
        self.assertEqual(len(data["items"]), 1)
        self.assertEqual(seen[0]["snippet"], "Short preview of the meeting")


class PrioJev(ProfileTestCase):
    def setUp(self):
        super().setUp()
        patcher = mock.patch.object(prio_jev, "_bodies", {})
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_automated_matches_gemini_notes(self):
        self.assertTrue(prio_jev.AUTOMATED.search(NOTES))
        self.assertTrue(prio_jev.AUTOMATED.search("Gemini Notes <gemini-notes@google.com>"))
        self.assertFalse(prio_jev.AUTOMATED.search("alice@acme.example"))

    def test_notes_body_leads_with_tasks_and_uses_its_own_cache_key(self):
        client = FakeClient([], {"t-1": owner_body()})
        used = set()
        body = prio_jev.thread_body(client, ACCOUNT, "t-1", "2026-12-07T10:27:55Z", used, TASKS_SUBJECT, True)
        self.assertTrue(body[0]["text"].startswith(f"Your meeting tasks from {TASKS_SUBJECT}:\n"))
        self.assertIn("- Reply to Alice: Answer the pricing question by Friday", body[0]["text"])
        self.assertEqual(used, {f"{ACCOUNT}/t-1/2026-12-07T10:27:55Z/mn"})
        self.assertEqual(client.thread_calls, ["t-1"])

    def test_old_truncated_body_never_masks_the_notes(self):
        key = f"{ACCOUNT}/t-1/2026-12-07T10:27:55Z"
        prio_jev._bodies[key] = [{"from": "x", "sent": "y", "text": "truncated before Suggested next steps"}]
        client = FakeClient([], {"t-1": owner_body()})
        body = prio_jev.thread_body(client, ACCOUNT, "t-1", "2026-12-07T10:27:55Z", set(), TASKS_SUBJECT, True)
        self.assertIn("Your meeting tasks from", body[0]["text"])
        self.assertEqual(prio_jev._bodies[key][0]["text"], "truncated before Suggested next steps")
        self.assertIn("Your meeting tasks from", prio_jev._bodies[f"{key}/mn"][0]["text"])

    def test_sweep_never_pulls_meeting_notes(self):
        client = FakeClient([dict(row("t-1", TASKS_SUBJECT, NOTES), participants=[ACCOUNT, NOTES, "alice@acme.example"])])
        seen = []

        def decide(states, questions):
            seen.extend(states)
            return [{"owes": {"p": 0.0}, "due": {"value": "no date"}} for _ in states]

        with mock.patch.object(prio_jev.jev, "decide_all", decide):
            data = prio_jev.sweep(ACCOUNT, date(2026, 12, 7), client, set())
        self.assertEqual(seen, [])
        self.assertEqual(data["items"], [])


if __name__ == "__main__":
    unittest.main()
