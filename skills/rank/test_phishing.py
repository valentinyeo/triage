import json
import os
import sys
import tempfile
import unittest
from datetime import date
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import combine
import judge_main
import meeting_notes
import phishing
import prio_jev

ACCOUNT = "alex@acme.example"
SCAM = "invoice@random-scam.example"
SUBJECT = "Action required: AWS account suspension pending"
OK = {"category": {"value": "money", "probs": {"money": 1.0}},
      "needs_reply": {"p": 0.9}, "urgency": {"probs": [0.0, 0.0, 0.0, 0.0, 1.0]}, "real_person": {"p": 0.9},
      "money_or_deadline": {"p": 0.9}, "security": {"p": 0.0}, "client": {"p": 0.0}, "noise": {"p": 0.0}}


class Detection(unittest.TestCase):
    def test_fake_vendor_senders_are_flagged(self):
        for sender, subject in [
            (SCAM, SUBJECT),
            (f"AWS Billing <{SCAM}>", SUBJECT),
            (f"AWS Billing <{SCAM}>", "Your invoice"),
            ("billing@amazon.com.random-scam.example", SUBJECT),
            (f'"billing@amazonaws.com" <{SCAM}>', SUBJECT),
        ]:
            self.assertTrue(phishing.is_brand_phishing(sender, subject), sender)

    def test_threat_in_the_snippet_is_flagged(self):
        self.assertTrue(phishing.is_brand_phishing(SCAM, "Notice", "Your PayPal account is locked"))

    def test_genuine_vendor_mail_is_kept(self):
        for sender, subject in [
            ("billing@amazonaws.com", SUBJECT),
            ("Amazon Web Services <no-reply@aws.amazon.com>", SUBJECT),
            ("CloudPlatform-noreply@google.com", "Action required: Google Cloud billing issue"),
            ("Cloudflare <noreply@notify.cloudflare.com>", "Your Cloudflare invoice is past due"),
        ]:
            self.assertFalse(phishing.is_brand_phishing(sender, subject), sender)

    def test_brand_without_threat_and_threat_without_brand_are_kept(self):
        self.assertFalse(phishing.is_brand_phishing("sam@client.example", "Moving our site to AWS"))
        self.assertFalse(phishing.is_brand_phishing("sam@client.example", "Invoice 12 is overdue"))

    def test_forwards_and_replies_are_kept(self):
        for prefix in ("Fwd: ", "FW: ", "Re: ", "AW: ", "WG: "):
            self.assertFalse(phishing.is_brand_phishing("sam@client.example", prefix + SUBJECT), prefix)

    def test_message_count(self):
        self.assertFalse(phishing.is_brand_phishing(SCAM, SUBJECT, message_count=2))
        self.assertTrue(phishing.is_brand_phishing(SCAM, SUBJECT, message_count=None))

    def test_missing_fields_are_kept(self):
        self.assertFalse(phishing.is_brand_phishing(None, None, None))
        self.assertFalse(phishing.is_brand_phishing("AWS Billing", SUBJECT))

    def test_own_company_is_exempt_but_consumer_domains_are_not(self):
        own = phishing.company_domains({ACCOUNT, "alex.morgan@gmail.com"})
        self.assertEqual(own, {"acme.example"})
        self.assertFalse(phishing.is_brand_phishing("ops@acme.example", SUBJECT, own_domains=own))
        self.assertFalse(phishing.is_brand_phishing("ops@mail.acme.example", SUBJECT, own_domains=own))
        self.assertTrue(phishing.is_brand_phishing("ops@notacme.example", SUBJECT, own_domains=own))
        self.assertTrue(phishing.is_brand_phishing("aws.billing@gmail.com", SUBJECT, own_domains=own))


class FakeClient:
    def __init__(self, rows):
        self.rows = rows
        self.archived = []

    def threads(self, account, labels, limit, start_date=None, pages=1):
        return list(self.rows)

    def thread(self, account, thread_id, messages=4):
        return {"messages": [{"body": "Suggested next steps\n[Owner] Pay the overdue Stripe invoice."}]}

    def archive(self, account, thread_id):
        self.archived.append(thread_id)


def row(thread_id, sender, subject=SUBJECT, labels=("INBOX", "UNREAD"), snippet="Short preview"):
    return {"thread_id": thread_id, "subject": subject, "snippet": snippet, "participants": [sender, ACCOUNT, "sam@client.example"],
            "messages": [{"from": sender}], "labels": list(labels), "message_count": 1,
            "last_message_at": "2026-12-07T10:27:55Z"}


class Pipeline(unittest.TestCase):
    def setUp(self):
        for patcher in (mock.patch.object(judge_main.identities, "my_emails", return_value={ACCOUNT, "alex.morgan@gmail.com"}),
                        mock.patch.object(prio_jev, "_bodies", {})):
            patcher.start()
            self.addCleanup(patcher.stop)

    def run_mail(self, rows):
        client, seen = FakeClient(rows), []

        def decide(states, questions):
            seen.extend(states)
            return [dict(OK) for _ in states]

        with tempfile.TemporaryDirectory() as folder:
            out = os.path.join(folder, "mail.json")
            with mock.patch.object(judge_main.superhuman, "Client", return_value=client), \
                    mock.patch.object(judge_main.jev, "decide_all", decide):
                judge_main.mail(ACCOUNT, out, 20)
            with open(out) as handle:
                return json.load(handle)["items"], seen, client

    def test_phishing_is_noise_without_jev_or_archive(self):
        genuine = row("t-real", "no-reply@aws.amazon.com")
        items, seen, client = self.run_mail([row("t-bare", SCAM), genuine, row("t-named", f"AWS Billing <{SCAM}>"),
                                             row("t-gmail", "aws.billing@gmail.com")])
        self.assertEqual([s["from"] for s in seen], ["no-reply@aws.amazon.com"])
        self.assertEqual(client.archived, [])
        found = {item["thread_id"]: item for item in items}
        for thread_id in ("t-bare", "t-named", "t-gmail"):
            item = found[thread_id]
            self.assertEqual(item["answers"]["noise"]["p"], 1.0)
            self.assertEqual(item["answers"]["money_or_deadline"]["p"], 0.0)
            self.assertEqual(item["answers"]["category"]["value"], "newsletter_promo")
            self.assertEqual(item["why"], judge_main.PHISHING_WHY)
            self.assertEqual(combine.score(item["answers"], True), 0.0)
        self.assertEqual(found["t-real"]["answers"]["money_or_deadline"]["p"], 0.9)

    def test_meeting_notes_with_a_vendor_task_still_reach_jev(self):
        with mock.patch.object(meeting_notes, "valentin_tasks", return_value=["Pay the overdue Stripe invoice"]):
            items, seen, _ = self.run_mail([row("t-notes", "gemini-notes@google.com", "Notes: Stripe payment overdue")])
        self.assertEqual(len(seen), 1)
        self.assertNotEqual(items[0]["why"], judge_main.PHISHING_WHY)

    def test_deadline_sweep_drops_phishing_and_keeps_owner_mail(self):
        client = FakeClient([row("t-scam", SCAM), row("t-client", "sam@client.example", "Invoice 12 is overdue"),
                             row("t-sent", "alex.morgan@gmail.com", "AWS invoice overdue", labels=("SENT",))])
        seen = []

        def decide(states, questions):
            seen.extend(states)
            return [{"owes": {"p": 0.9}, "due": {"value": "overdue"}} for _ in states]

        with mock.patch.object(prio_jev.jev, "decide_all", decide):
            data = prio_jev.sweep(ACCOUNT, date(2026, 12, 7), client, set())
        self.assertEqual([item["thread_id"] for item in data["items"]], ["t-client", "t-sent"])
        self.assertEqual(len(seen), 2)


if __name__ == "__main__":
    unittest.main()
