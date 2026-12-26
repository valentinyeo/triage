import json
import os
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import ingest_triage_web
import jev
import profile
import summarize

OWNER = "Alex"
MAIL = "alex@acme.example"
TEST_PROFILE = {"accounts": [MAIL], "owner_name": OWNER, "context": "Alex runs acme."}
HEADLINE = "Launch date needs your approval"
ANSWER = {
    "headline": HEADLINE,
    "why_now": "Sam cannot book the venue until you approve the launch date.",
    "what": "The launch plan is ready and waits for one approval.",
    "new": "Sam asked for a yes by Friday.",
    "next_action": "Reply yes or no to the launch date.",
    "who_waits": "Sam",
    "due": "2026-12-04",
}


def topic(thread_id="t1", **extra):
    row = {"source": "slack", "account": "acme", "thread_id": thread_id, "subject": "#acme-launch", "case": "#acme-launch",
           "from": "Sam", "last_message_at": "2026-12-02T09:00:00Z", "noise": 0.1, "score": 60.0, "turn": "me", "resolved": False,
           "text": "Can you approve the launch date?",
           "full": [{"f": "Sam", "t": "2026-12-02T09:00:00Z", "x": "Can you approve the launch date?"}]}
    row.update(extra)
    return row


def response(content, cost=0.001):
    return {"model": summarize.MODEL, "usage": {"cost": cost}, "choices": [{"message": {"content": content}}]}


class Selection(unittest.TestCase):
    def ids(self, rows):
        return [t["thread_id"] for t in summarize.select(rows)]

    def test_skips_resolved_and_noisy_topics(self):
        rows = [topic("resolved", resolved=True), topic("noisy", noise=0.8), topic("kept", noise=0.79)]
        self.assertEqual(self.ids(rows), ["kept"])

    def test_takes_every_active_topic_whatever_its_score_or_turn(self):
        rows = [topic("fyi", score=5.0, turn="them"), topic("mine", score=1, turn="me"), topic("high", score=25, turn="them"),
                topic("event", source="calendar", score=0.0, noise=None, turn=None), topic("done", score=90, resolved=True),
                topic("promo", score=5.0, turn="them", noise=0.8)]
        self.assertEqual(self.ids(rows), ["high", "fyi", "mine", "event"])

    def test_cap_keeps_the_highest_scores(self):
        rows = [topic(f"t{n}", score=n) for n in range(summarize.MAX_TOPICS + 5)]
        ids = self.ids(rows)
        self.assertEqual(len(ids), 250)
        self.assertEqual((ids[0], ids[-1]), ("t254", "t5"))


class Parsing(unittest.TestCase):
    def test_plain_and_fenced_json_give_the_same_summary(self):
        raw = json.dumps(ANSWER)
        self.assertEqual(summarize.parse(raw), ANSWER)
        self.assertEqual(summarize.parse(f"```json\n{raw}\n```"), ANSWER)
        self.assertEqual(summarize.parse(f"```\n{raw}\n```\n"), ANSWER)

    def test_unusable_answers_are_rejected(self):
        for raw in (None, "", "not json", '{"headline": "cut', "[]", "{}", json.dumps(dict(ANSWER, what=None)), json.dumps(dict(ANSWER, why_now=" "))):
            with self.subTest(raw=raw), self.assertRaises(summarize.SummaryError):
                summarize.parse(raw)

    def test_text_is_trimmed_and_bounded(self):
        out = summarize.parse(json.dumps(dict(ANSWER, what="  Plan ready \u2014 one\napproval left ", why_now="word " * 200)))
        self.assertEqual(out["what"], "Plan ready, one approval left")
        self.assertEqual(len(out["why_now"].split()), summarize.MAX_WORDS["why_now"])

    def test_optional_fields_fall_back_to_blank(self):
        out = summarize.parse(json.dumps(dict(ANSWER, new=None, who_waits=None, due="next Friday")))
        self.assertEqual((out["new"], out["who_waits"], out["due"]), ("", "", ""))

    def test_one_word_headline_is_dropped(self):
        self.assertEqual(summarize.parse(json.dumps(dict(ANSWER, headline="#acme-launch")))["headline"], "")


    def test_json_wrapped_in_prose_is_extracted(self):
        raw = json.dumps(ANSWER)
        self.assertEqual(summarize.parse(f"Here is the summary:\n{raw}\nHope this helps."), ANSWER)
        self.assertEqual(summarize.parse(f"Sure.\n```json\n{raw}\n```\nDone."), ANSWER)
        for broken in ("Here you go: {not json}", "} nothing {", f"Here: {raw[:-20]}"):
            with self.subTest(raw=broken), self.assertRaises(summarize.SummaryError):
                summarize.parse(broken)


class Prompt(unittest.TestCase):
    def test_version_and_room_for_a_full_answer(self):
        self.assertEqual(summarize.VERSION, "v2-you")
        self.assertGreaterEqual(summarize.MAX_TOKENS, 512)

    def test_instructions_speak_to_the_owner_and_lead_with_duties(self):
        text = summarize.instructions(OWNER, "Alex runs acme.")
        for part in ('"you" and "your"', "Never write about Alex in the third person", "ENTIRE thread from the oldest message to the newest",
                     "bot stand-up recaps", "aimed at Alex", "LEAD with those exact concrete items", "why this case was surfaced"):
            with self.subTest(part=part):
                self.assertIn(part, text)

    def test_state_carries_the_ranker_reasons(self):
        signals = {"why": "action for you", "u_why": "due this week", "i_why": "client work", "due": "2026-12-04", "due_why": "promised Friday",
                   "turn": "me", "act": 0.8, "mine": 0.0, "score": 60.0}
        sent = json.loads(summarize.state(topic(**signals), [{"f": "Sam", "t": "1", "x": "Hi"}]))
        self.assertEqual(sent["ranker_signals"], signals)
        self.assertEqual(sent["messages_oldest_first"][0]["x"], "Hi")
        bare = json.loads(summarize.state({"source": "mail", "why": None, "due_why": ""}, "Hi"))
        self.assertEqual((bare["ranker_signals"], bare["text"]), ({}, "Hi"))


class Run(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.folder = os.path.join(temp.name, "run-1")
        os.mkdir(self.folder)
        self.api = mock.Mock(return_value=response(json.dumps(ANSWER)))
        self.key = mock.Mock(return_value="test")
        for patcher in (
                mock.patch.object(profile, "load_profile", lambda path=None: dict(profile.DEFAULT_PROFILE, **TEST_PROFILE)),
                mock.patch.object(summarize, "CACHE_PATH", os.path.join(temp.name, "state", "cache.json")),
                mock.patch.object(summarize, "request_completion", self.api),
                mock.patch.object(summarize.time, "sleep"),
                mock.patch.object(jev, "key", self.key),
                mock.patch.object(jev, "LOG", os.path.join(self.folder, "jev-cost.log"))):
            patcher.start()
            self.addCleanup(patcher.stop)

    def write(self, name, data):
        with open(os.path.join(self.folder, name), "w") as handle:
            json.dump(data, handle)

    def sweep(self, *topics, fulls=None):
        self.write("priorities.json", {"items": list(topics), "judged": 7, "asked": 9})
        self.write("prio-full.json", fulls or {})
        with mock.patch.dict(jev.spent, {"cost": 0.0, "calls": 0, "model": None}, clear=True):
            summarize.run(self.folder)
        with open(os.path.join(self.folder, "priorities.json")) as handle:
            return json.load(handle)

    def test_summary_and_headline_are_written_and_subject_is_kept(self):
        data = self.sweep(topic())
        row = data["items"][0]
        self.assertEqual(set(row["summary"]), set(ingest_triage_web.SUMMARY_TEXT) | {"people", "sources"})
        self.assertEqual(row["summary"]["why_now"], ANSWER["why_now"])
        self.assertEqual((row["summary"]["people"], row["summary"]["sources"]), ([], []))
        self.assertEqual((row["case"], row["subject"]), (HEADLINE, "#acme-launch"))
        self.assertEqual((data["judged"], data["asked"]), (7, 9))

    def test_blank_headline_keeps_the_old_case(self):
        self.api.return_value = response(json.dumps(dict(ANSWER, headline="")))
        row = self.sweep(topic())["items"][0]
        self.assertEqual(row["case"], "#acme-launch")
        self.assertEqual(row["summary"]["what"], ANSWER["what"])

    def test_unchanged_thread_costs_no_call(self):
        self.sweep(topic())
        self.api.reset_mock()
        self.key.reset_mock()
        row = self.sweep(topic(score=80.0))["items"][0]
        self.api.assert_not_called()
        self.key.assert_not_called()
        self.assertEqual((row["case"], row["summary"]["what"]), (HEADLINE, ANSWER["what"]))

    def test_new_message_asks_again(self):
        first = topic()
        self.sweep(first)
        reply = {"f": "Sam", "t": "2026-12-02T10:00:00Z", "x": "Any news?"}
        self.sweep(topic(last_message_at=reply["t"], full=first["full"] + [reply]))
        self.assertEqual(self.api.call_count, 2)

    def test_new_mail_body_asks_again(self):
        mail = topic(source="mail", account=MAIL)
        key = f"{MAIL}/t1"
        self.sweep(mail, fulls={key: [{"f": "Sam", "t": "1", "x": "First"}]})
        self.sweep(mail, fulls={key: [{"f": "Sam", "t": "1", "x": "First"}, {"f": "Sam", "t": "2", "x": "Second"}]})
        self.assertEqual(self.api.call_count, 2)
        self.assertIn("Second", self.api.call_args.args[1])

    def test_expired_summary_asks_again(self):
        self.sweep(topic())
        with mock.patch.object(summarize, "CACHE_DAYS", -1):
            self.sweep(topic())
        self.assertEqual(self.api.call_count, 2)

    def test_one_bad_answer_leaves_the_others_and_is_not_cached(self):
        def answer(system, user):
            if "broken" in user:
                return response("not json")
            if "refused" in user:
                raise summarize.SummaryError("HTTP 402: needs $5.00 credit")
            return response(json.dumps(ANSWER))
        self.api.side_effect = answer
        rows = [topic("good"), topic("bad", subject="broken"), topic("poor", subject="refused")]
        good, bad, poor = self.sweep(*rows)["items"]
        self.assertIn("summary", good)
        self.assertNotIn("summary", bad)
        self.assertNotIn("summary", poor)
        self.assertEqual(bad["case"], "#acme-launch")
        self.assertEqual(ingest_triage_web.cost(self.folder), 0.003)
        self.api.reset_mock()
        self.sweep(*rows)
        self.assertEqual(self.api.call_count, 3)

    def test_unusable_first_answer_is_asked_again(self):
        for first in (response("not json"), response(json.dumps(dict(ANSWER, what=" "))), {"choices": []}):
            with self.subTest(first=first):
                self.api.reset_mock()
                self.api.side_effect = [first, response(json.dumps(ANSWER))]
                self.assertEqual(summarize.summarize_one(topic(), "Hi", "system"), ANSWER)
                self.assertEqual(self.api.call_count, 2)

    def test_failed_request_is_not_repeated(self):
        self.api.side_effect = summarize.SummaryError("HTTP 402")
        with self.assertRaises(summarize.SummaryError):
            summarize.summarize_one(topic(), "Hi", "system")
        self.assertEqual(self.api.call_count, 1)

    def test_responses_without_choices_do_not_crash(self):
        for data in ({}, {"choices": []}, {"choices": [{"message": None}]}, []):
            with self.subTest(data=data):
                self.api.return_value = data
                self.assertNotIn("summary", self.sweep(topic())["items"][0])

    def test_missing_key_still_serves_the_cache(self):
        self.sweep(topic("old"))
        self.key.side_effect = jev.JevError("no key")
        old, new = self.sweep(topic("old"), topic("new"))["items"]
        self.assertIn("summary", old)
        self.assertNotIn("summary", new)

    def test_ingest_payload_carries_summary_headline_and_cost(self):
        self.write("ranked.json", {"items": []})
        self.sweep(topic())
        payload = ingest_triage_web.payload(self.folder)
        row = payload["topics"][0]
        self.assertEqual((row["case"], row["subject"]), (HEADLINE, "#acme-launch"))
        self.assertEqual(row["summary"], dict({k: ANSWER[k] for k in ingest_triage_web.SUMMARY_TEXT}, people=[], sources=[]))
        self.assertEqual(payload["run"]["cost_usd"], 0.001)


if __name__ == "__main__":
    unittest.main()
