import contextlib
import io
import json
import os
import sys
import tempfile
import unittest
from datetime import date, datetime, timedelta, timezone
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import judge_main
import meeting_invites
import prio_jev
import superhuman

ACCOUNT = "alex@acme.example"
REAL_1 = "Updated invitation: Creative Machine; Working Session  @ Wed Dec 16, 2026 10:30am - 11am (CET) (Alex Morgan)"
REAL_2 = "Updated invitation: Creative Machine; Working Session  @ Tue Dec 15, 2026 2pm - 2:30pm (CET) (Alex Morgan)"
REAL_3 = "Invitation: Acme x Contoso | Weekly Catch up @ Thu Dec 3, 2026 4pm - 4:30pm (CET) (alex@acme.example)"
PAST_SUBJECT = "Invitation: Old Sync @ Tue Dec 15, 2020 2pm - 2:30pm (CET) (Alex Morgan)"
FUTURE_SUBJECT = "Invitation: Future Sync @ Tue Dec 15, 2099 2pm - 2:30pm (CET) (Alex Morgan)"
OK = {"category": {"value": "person_waiting", "probs": {"person_waiting": 0.8, "notification": 0.2}},
      "needs_reply": {"p": 0.9}, "urgency": {"probs": [0.0, 0.1, 0.2, 0.3, 0.4]}, "real_person": {"p": 0.9},
      "money_or_deadline": {"p": 0.1}, "security": {"p": 0.0}, "client": {"p": 0.7}, "noise": {"p": 0.0}}


class Detection(unittest.TestCase):
    def test_all_invitation_prefixes_are_recognized(self):
        for subject in [
            "Invitation: Sync",
            "Updated invitation: Sync",
            "Updated invitation with note: Sync",
            "Canceled event: Sync",
            "Cancelled event: Sync",
            "Canceled event with note: Sync",
            "Cancelled event with note: Sync",
            "Accepted: Sync",
            "Declined: Sync",
            "Tentative: Sync",
            "  updated invitation: Sync",
        ]:
            self.assertTrue(meeting_invites.is_invitation(subject), subject)

    def test_replies_forwards_and_other_subjects_are_rejected(self):
        for subject in [
            "Re: Updated invitation: Sync",
            "Fwd: Invitation: Sync",
            "RE: Invitation: Sync",
            "FW: Accepted: Sync",
            "Meeting notes from Sync",
            "",
            None,
        ]:
            self.assertFalse(meeting_invites.is_invitation(subject), subject)


class Parsing(unittest.TestCase):
    def test_real_google_calendar_subjects(self):
        self.assertEqual(meeting_invites.parse_invitation_end(REAL_1),
                         datetime(2026, 12, 16, 10, 0, tzinfo=timezone.utc))
        self.assertEqual(meeting_invites.parse_invitation_end(REAL_2),
                         datetime(2026, 12, 15, 13, 30, tzinfo=timezone.utc))
        self.assertEqual(meeting_invites.parse_invitation_end(REAL_3),
                         datetime(2026, 12, 3, 15, 30, tzinfo=timezone.utc))

    def test_timed_formats_and_timezones(self):
        cases = [
            ("Invitation: Sync @ Wed Dec 16, 2026 10:30am – 11am (CEST)", datetime(2026, 12, 16, 9, 0, tzinfo=timezone.utc)),
            ("Invitation: Sync @ Thu Dec 3, 2026 14:00 - 14:30 (UTC)", datetime(2026, 12, 3, 14, 30, tzinfo=timezone.utc)),
            ("Invitation: Sync @ Dec 15, 2026 2pm - 2:30pm (CET)", datetime(2026, 12, 15, 13, 30, tzinfo=timezone.utc)),
            ("Invitation: Sync @ Fri Dec 11, 2026 12pm - 1pm (America/New_York)", datetime(2026, 12, 11, 18, 0, tzinfo=timezone.utc)),
            ("Invitation: Sync @ Wed Jul 1, 2026 10am - 11am (Europe/Berlin)", datetime(2026, 7, 1, 9, 0, tzinfo=timezone.utc)),
            ("Invitation: Sync @ Thu Dec 3, 2026 14:00 - 14:30 (GMT+2)", datetime(2026, 12, 3, 12, 30, tzinfo=timezone.utc)),
            ("Invitation: Sync @ Thu Dec 3, 2026 14:00 - 14:30 (UTC+05:30)", datetime(2026, 12, 3, 9, 0, tzinfo=timezone.utc)),
        ]
        for subject, expected in cases:
            self.assertEqual(meeting_invites.parse_invitation_end(subject), expected, subject)

    def test_cross_day_and_same_day_rollover(self):
        cross = "Invitation: Sync @ Thu Dec 3, 2026 11pm - Fri Dec 4, 2026 1am (CET)"
        rollover = "Invitation: Sync @ Thu Dec 3, 2026 11pm - 1am (CET)"
        expected = datetime(2026, 12, 4, 0, 0, tzinfo=timezone.utc)
        self.assertEqual(meeting_invites.parse_invitation_end(cross), expected)
        self.assertEqual(meeting_invites.parse_invitation_end(rollover), expected)

    def test_single_start_without_end_adds_one_hour(self):
        subject = "Invitation: Sync @ Thu Dec 3, 2026 2pm (CET)"
        self.assertEqual(meeting_invites.parse_invitation_end(subject),
                         datetime(2026, 12, 3, 14, 0, tzinfo=timezone.utc))

    def test_all_day_single_and_range_end_at_end_of_day_in_berlin(self):
        single = "Invitation: Out of office @ Thu Dec 3, 2026 (Alex Morgan)"
        multi = "Invitation: Out of office @ Thu Dec 3, 2026 - Fri Dec 4, 2026 (Alex Morgan)"
        self.assertEqual(meeting_invites.parse_invitation_end(single),
                         datetime(2026, 12, 3, 22, 59, 59, tzinfo=timezone.utc))
        self.assertEqual(meeting_invites.parse_invitation_end(multi),
                         datetime(2026, 12, 4, 22, 59, 59, tzinfo=timezone.utc))

    def test_recurring_series_are_never_parsed(self):
        for subject in [
            "Invitation: Sync @ Weekly from 2pm to 2:30pm on Tuesday (CET)",
            "Invitation: Sync @ Daily from 9am to 9:30am on weekdays (CET)",
            "Invitation: Sync @ Monthly on the first Monday (CET)",
            "Invitation: Sync @ Yearly on Jan 1 (CET)",
            "Invitation: Sync @ Every Thursday at 2pm (CET)",
            "Invitation: Sync @ from 2pm to 2:30pm on Tuesday (CET)",
        ]:
            self.assertIsNone(meeting_invites.parse_invitation_end(subject), subject)

    def test_unknown_timezone_or_missing_date_segment_returns_none(self):
        self.assertIsNone(meeting_invites.parse_invitation_end(
            "Invitation: Sync @ Thu Dec 3, 2026 2pm - 2:30pm (Mars/Olympus)"))
        self.assertIsNone(meeting_invites.parse_invitation_end(
            "Invitation: Sync @ Thu Dec 3, 2026 2pm - 2:30pm (XYZ)"))
        self.assertIsNone(meeting_invites.parse_invitation_end("Invitation: Sync without a date"))
        self.assertIsNone(meeting_invites.parse_invitation_end("Re: Updated invitation: Sync @ Thu Dec 3, 2020 2pm - 2:30pm (CET)"))


class PastChecks(unittest.TestCase):
    def test_past_ongoing_and_future(self):
        self.assertTrue(meeting_invites.is_past_invitation(
            REAL_2, now=datetime(2026, 12, 15, 13, 31, tzinfo=timezone.utc)))
        self.assertFalse(meeting_invites.is_past_invitation(
            REAL_2, now=datetime(2026, 12, 15, 13, 15, tzinfo=timezone.utc)))
        self.assertFalse(meeting_invites.is_past_invitation(
            REAL_2, now=datetime(2026, 12, 15, 12, 59, tzinfo=timezone.utc)))

    def test_multi_message_threads_are_never_past(self):
        self.assertFalse(meeting_invites.is_past_invitation(
            PAST_SUBJECT, now=datetime(2026, 12, 16, tzinfo=timezone.utc), message_count=2))

    def test_recurring_replied_and_unknown_are_never_past(self):
        now = datetime(2030, 1, 1, tzinfo=timezone.utc)
        for subject in [
            "Invitation: Sync @ Weekly from 2pm to 2:30pm on Tuesday (CET)",
            "Re: Updated invitation: Creative Machine @ Tue Dec 15, 2020 2pm - 2:30pm (CET)",
            "Fwd: Invitation: Creative Machine @ Tue Dec 15, 2020 2pm - 2:30pm (CET)",
            "Invitation: Sync @ Thu Dec 3, 2020 2pm - 2:30pm (Mars/Olympus)",
        ]:
            self.assertFalse(meeting_invites.is_past_invitation(subject, now=now), subject)

    def test_all_day_past_today_future_and_range(self):
        subject = "Invitation: Out of office @ Thu Dec 3, 2026 (Alex Morgan)"
        multi = "Invitation: Out of office @ Thu Dec 3, 2026 - Fri Dec 4, 2026 (Alex Morgan)"
        self.assertFalse(meeting_invites.is_past_invitation(
            subject, now=datetime(2026, 12, 2, 12, 0, tzinfo=timezone.utc)))
        self.assertFalse(meeting_invites.is_past_invitation(
            subject, now=datetime(2026, 12, 3, 12, 0, tzinfo=timezone.utc)))
        self.assertTrue(meeting_invites.is_past_invitation(
            subject, now=datetime(2026, 12, 3, 23, 30, tzinfo=timezone.utc)))
        self.assertFalse(meeting_invites.is_past_invitation(
            multi, now=datetime(2026, 12, 4, 12, 0, tzinfo=timezone.utc)))
        self.assertTrue(meeting_invites.is_past_invitation(
            multi, now=datetime(2026, 12, 5, 0, 0, tzinfo=timezone.utc)))

    def test_naive_now_is_treated_as_utc(self):
        self.assertTrue(meeting_invites.is_past_invitation(PAST_SUBJECT, now=datetime(2021, 1, 1)))
        self.assertFalse(meeting_invites.is_past_invitation(FUTURE_SUBJECT, now=datetime(2021, 1, 1)))


class FakeClient:
    def __init__(self, rows, archive_fail=()):
        self.rows = rows
        self.archive_fail = set(archive_fail)
        self.archived = []
        self.thread_calls = []

    def threads(self, account, labels, limit, start_date=None, pages=1):
        return list(self.rows)

    def thread(self, account, thread_id, messages=4):
        self.thread_calls.append(thread_id)
        return {"messages": []}

    def archive(self, account, thread_id):
        if thread_id in self.archive_fail:
            raise superhuman.SuperhumanError("archive failed")
        self.archived.append((account, thread_id))
        return {"archived": True}


def row(thread_id, subject, message_count=1, participants=None):
    return {"thread_id": thread_id, "subject": subject, "snippet": "<div>Short preview</div>",
            "participants": participants or [ACCOUNT, "calendar-notification@google.com"],
            "labels": ["INBOX", "UNREAD"], "message_count": message_count,
            "last_message_at": "2026-12-07T10:27:55Z"}


class JudgeMail(unittest.TestCase):
    def run_mail(self, threads, archive_fail=()):
        client = FakeClient(threads, archive_fail)
        seen = []

        def decide(states, questions):
            seen.extend(states)
            return [dict(OK) for _ in states]

        out = os.path.join(tempfile.mkdtemp(), "mail.json")
        err = io.StringIO()
        with mock.patch.object(judge_main.superhuman, "Client", return_value=client), \
                mock.patch.object(judge_main.jev, "decide_all", decide), \
                contextlib.redirect_stderr(err):
            judge_main.mail(ACCOUNT, out, 20)
        with open(out) as handle:
            return json.load(handle), seen, client, err.getvalue()

    def test_past_single_message_invitation_is_archived_and_skips_jev(self):
        data, seen, client, _ = self.run_mail([row("t-past", PAST_SUBJECT)])
        self.assertEqual(client.archived, [(ACCOUNT, "t-past")])
        self.assertEqual(seen, [])
        item = data["items"][0]
        self.assertEqual(item["answers"]["noise"]["p"], 1.0)
        self.assertEqual(item["why"], "past meeting invitation")

    def test_archive_error_does_not_crash_and_still_skips_jev(self):
        data, seen, client, err = self.run_mail([row("t-past", PAST_SUBJECT)], archive_fail={"t-past"})
        self.assertEqual(client.archived, [])
        self.assertEqual(seen, [])
        self.assertIn("archive t-past failed", err)
        item = data["items"][0]
        self.assertEqual(item["answers"]["noise"]["p"], 1.0)
        self.assertEqual(item["why"], "past meeting invitation")

    def test_future_or_multi_message_invitation_still_goes_to_jev(self):
        data, seen, client, _ = self.run_mail([
            row("t-future", FUTURE_SUBJECT),
            row("t-thread", PAST_SUBJECT, message_count=2),
        ])
        self.assertEqual(client.archived, [])
        self.assertEqual([s["subject"] for s in seen], [FUTURE_SUBJECT, PAST_SUBJECT])
        self.assertEqual(len(data["items"]), 2)


class PrioJev(unittest.TestCase):
    def setUp(self):
        patcher = mock.patch.object(prio_jev, "_bodies", {})
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_sweep_filters_past_invitations_before_jev(self):
        people = [ACCOUNT, "organizer@example.com"]
        client = FakeClient([row("t-past", PAST_SUBJECT, participants=people),
                             row("t-future", FUTURE_SUBJECT, participants=people)])
        seen = []

        def decide(states, questions):
            seen.extend(states)
            return [{"owes": {"p": 0.0}, "due": {"value": "no date"}} for _ in states]

        with mock.patch.object(prio_jev.jev, "decide_all", decide):
            data = prio_jev.sweep(ACCOUNT, date(2026, 12, 7), client, set())
        self.assertEqual([s["subject"] for s in seen], [FUTURE_SUBJECT])
        self.assertEqual(data["items"], [])


if __name__ == "__main__":
    unittest.main()
