import json
import os
import sys
import tempfile
import unittest
from datetime import date, datetime, timezone
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import collect
import ingest_triage_web
import prio
import prio_jev
import profile
import superhuman

NOW = datetime(2026, 12, 2, 12, tzinfo=timezone.utc)
TODAY = date(2026, 12, 2)
FLOOR = 1796000000.0
ME = "U0OWNER0001"
OWNER = "Alex"
OWNER_FULL = "Alex Rivera"
OWNER_MAIL = "alex@acme.example"
PARTNER_MAIL = "pat@vendor.example"

TEST_PROFILE = {
    "accounts": [OWNER_MAIL],
    "owner_name": OWNER,
    "owner_full_name": OWNER_FULL,
    "my_names": [OWNER, OWNER_FULL],
    "my_slack_ids": [ME],
    "mine_projects": ["acme"],
    "vip_pattern": r"\b(?:vip person|dana chen)\b",
    "context": "Inbox ranking for Alex.",
    "tags": {"Acme": "Acme work", "Other": "Everything else"},
}


def slack_row(channel, ts, sender, text, root=None, user="U0OTHER", reactions=None):
    stamp = datetime.fromtimestamp(float(ts), timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    link = f"https://acme.slack.com/archives/{channel['channel']}/p{ts.replace('.', '')}"
    if root:
        link += f"?thread_ts={root}"
    message = {"ts": ts, "thread_ts": root or "", "user": user, "text": text}
    if reactions is not None:
        message["reactions"] = reactions
    return {"channel": channel, "kind": "channel", "sender": sender, "text": text, "permalink": link,
            "time_utc": stamp, "message": message}


class ProfiledTest(unittest.TestCase):
    def setUp(self):
        self.patcher = mock.patch.object(profile, "load_profile", lambda path=None: dict(TEST_PROFILE))
        self.patcher.start()
        self.addCleanup(self.patcher.stop)


class SlackReactions(ProfiledTest):
    def test_format_reactions_names_other_and_owner(self):
        self.assertEqual(collect.format_reactions([{"name": "raised_hands", "users": ["U0OTHER"], "count": 1}]),
                         " [other reacted :raised_hands:]")
        self.assertEqual(collect.format_reactions([{"name": "thumbsup", "users": [ME], "count": 1}]),
                         f" [{OWNER} reacted :thumbsup:]")
        self.assertEqual(collect.format_reactions([{"name": "eyes", "users": [], "count": 2}]),
                         " [other reacted :eyes:]")
        self.assertEqual(collect.format_reactions([]), "")
        self.assertEqual(collect.format_reactions(None), "")

    def test_slack_mine_appends_reactions_to_full_and_text(self):
        channel = {"channel": "C0CRO", "name": "cro", "workspace": "acme"}
        rows = [
            slack_row(channel, "1796200000.000100", OWNER_FULL, "No need to be the middle man", user=ME,
                      reactions=[{"name": "raised_hands", "users": ["U0OTHER"], "count": 1}]),
            slack_row(channel, "1796200100.000200", "Sam", "Thanks", root="1796200000.000100", user="U0OTHER",
                      reactions=[{"name": "thumbsup", "users": [ME], "count": 1}]),
        ]
        with mock.patch.object(collect, "run", lambda args: json.dumps(rows)), \
                mock.patch.object(collect, "muted_channels", lambda: set()):
            out = collect.slack_mine("acme", FLOOR)
        row = out["C0CRO-1796200000.000100"]
        self.assertEqual(row["full"][0]["x"], "No need to be the middle man [other reacted :raised_hands:]")
        self.assertEqual(row["full"][1]["x"], f"Thanks [{OWNER} reacted :thumbsup:]")
        self.assertIn("[other reacted :raised_hands:]", row["text"])
        self.assertIn(f"[{OWNER} reacted :thumbsup:]", row["text"])


class WhatsAppReactions(ProfiledTest):
    def test_reaction_messages_attach_to_target(self):
        chat = {"jid": "15550100123@s.whatsapp.net", "account": "whatsapp", "name": "Sam"}
        target = {"ID": "M1", "Timestamp": "2026-12-02T09:00:00Z", "FromMe": False, "SenderName": "Sam",
                  "Text": "No need to be the middle man", "ChatJID": chat["jid"]}
        rows = [
            {"chat": chat, "message": target},
            {"chat": chat, "message": {"ReactionToID": "M1", "Timestamp": "2026-12-02T09:01:00Z", "FromMe": False,
                                       "Text": "🙏", "ChatJID": chat["jid"], "ChatName": "Sam"}},
            {"chat": chat, "message": {"ReactionToID": "M1", "Timestamp": "2026-12-02T09:02:00Z", "FromMe": True,
                                       "Text": "👍", "ChatJID": chat["jid"], "ChatName": "Sam"}},
        ]
        with mock.patch.object(collect, "run", lambda args: json.dumps(rows)), \
                mock.patch.object(collect, "projects", lambda: ["acme"]), \
                mock.patch.object(collect, "add_voice_text", lambda *args: None):
            out = collect.whatsapp()
        self.assertEqual(len(out), 1)
        self.assertEqual(out[0]["message_count"], 1)
        self.assertEqual(len(out[0]["full"]), 1)
        self.assertEqual(out[0]["full"][0]["x"], f"No need to be the middle man [other reacted 🙏; {OWNER} reacted 👍]")
        self.assertIn("other reacted 🙏", out[0]["text"])
        self.assertIn(f"{OWNER} reacted 👍", out[0]["text"])


class ThreadMessages(ProfiledTest):
    def test_thread_messages_prefers_texts_then_full(self):
        x = {"id": "slack/acme/D1", "source": "slack",
             "full": [{"f": "Sam", "t": "2026-12-02T09:00:00Z", "x": "Hi"},
                      {"f": OWNER_FULL, "t": "2026-12-02T09:01:00Z", "x": "Done"}]}
        msgs = prio_jev.thread_messages(x, {})
        self.assertEqual([m["text"] for m in msgs], ["Hi", "Done"])
        self.assertEqual([m["from"] for m in msgs], ["Sam", OWNER_FULL])
        self.assertEqual(prio_jev.thread_messages(x, {"slack/acme/D1": [{"text": "override"}]}), [{"text": "override"}])
        self.assertIsNone(prio_jev.thread_messages({"id": "slack/acme/D2", "text": "flat"}, {}))

    def test_build_state_sends_chronological_messages_without_reversed_text(self):
        for source, thread_id in (("slack", "D1"), ("whatsapp", "wa-1")):
            x = {"id": f"{source}/acme/{thread_id}", "source": source, "subject": "dm:Sam", "from": "Sam",
                 "text": f"{OWNER}: newest | Sam: oldest",
                 "full": [{"f": "Sam", "t": "2026-12-02T09:00:00Z", "x": "oldest"},
                          {"f": OWNER_FULL, "t": "2026-12-02T09:01:00Z", "x": "newest"}],
                 "turn": "them", "last_message_at": "2026-12-02T09:01:00Z"}
            state = prio_jev.build_state(x, {}, TODAY)
            self.assertNotIn("text", state)
            self.assertEqual([m["text"] for m in state["messages"]], ["oldest", "newest"])
            self.assertEqual(state["messages"][0], {"from": "Sam", "sent": "2026-12-02T09:00:00Z", "text": "oldest"})
        flat = {"id": "slack/acme/D3", "source": "slack", "text": "flat only", "turn": "me"}
        state = prio_jev.build_state(flat, {}, TODAY)
        self.assertEqual(state["text"], "flat only")
        self.assertIsNone(state["messages"])

    def test_judge_fingerprint_changes_when_reactions_change(self):
        base = {"id": "slack/acme/D1", "source": "slack", "from": "Sam", "last_message_at": "2026-12-02T09:01:00Z",
                "turn": "them", "subject": "dm:Sam",
                "full": [{"f": "Sam", "t": "2026-12-02T09:00:00Z", "x": "No need to be the middle man"}]}
        reacted = dict(base, full=[{"f": "Sam", "t": "2026-12-02T09:00:00Z",
                                    "x": "No need to be the middle man [other reacted :raised_hands:]"}])
        first = prio_jev.judge_fingerprint(base, {}, TODAY)
        self.assertEqual(first, prio_jev.judge_fingerprint(dict(base), {}, TODAY))
        self.assertNotEqual(first, prio_jev.judge_fingerprint(reacted, {}, TODAY))


class MailTurn(ProfiledTest):
    def test_mail_last_sender_owner_makes_turn_them(self):
        with tempfile.TemporaryDirectory() as folder:
            with open(os.path.join(folder, "ranked.json"), "w") as handle:
                json.dump({"items": [{"source": "mail", "account": OWNER_MAIL, "thread_id": "renewal-1",
                                      "subject": "Vendor renewal", "from": PARTNER_MAIL,
                                      "last_message_at": "2026-12-02T10:00:00Z", "unread": False, "noise": 0.1}]}, handle)
            with open(os.path.join(folder, "prio-full.json"), "w") as handle:
                json.dump({f"{OWNER_MAIL}/renewal-1": [
                    {"f": PARTNER_MAIL, "t": "2026-12-01T10:00:00Z", "x": "Please renew"},
                    {"f": OWNER_MAIL, "t": "2026-12-02T10:00:00Z", "x": "Renewal sent"}]}, handle)
            rows = prio.items(folder)
        self.assertEqual(len(rows), 1)
        self.assertEqual(rows[0]["turn"], "them")
        self.assertEqual(prio.turn_of({"from": PARTNER_MAIL, "source": "mail", "unread": False,
                                       "full": [{"f": OWNER_MAIL}]}), "them")
        self.assertEqual(prio.turn_of({"from": PARTNER_MAIL, "source": "mail", "last_from_me": True}), "them")


class ResolvedThreads(ProfiledTest):
    def judge(self, resolved, **extra):
        data = {"u": 2, "i": 2, "mine": 1, "tag": "Other", "act": 0.1, "owes": 0.1, "resolved": resolved,
                "own_promise": 0.0, "last_promise": 0.1, "know": 0.1}
        data.update(extra)
        return data

    def build_one(self, row, judged):
        row = dict(row)
        row["id"] = f"{row['account']}/{row['thread_id']}"
        return prio.build([row], {row["id"]: judged}, NOW, TODAY)[0]

    def test_reaction_marks_thread_resolved(self):
        row = {"source": "slack", "account": "acme", "thread_id": "D0SAM",
               "url": "https://acme.slack.com/archives/D0SAM/p1796200000000100",
               "subject": "dm:Sam Patel", "from": "Sam Patel", "last_message_at": "2026-12-02T11:00:00Z",
               "turn": "me", "reply_to_me": True, "mention": True,
               "text": f"{OWNER_FULL}: No need to be the middle man [other reacted :raised_hands:]",
               "full": [{"f": "Sam Patel", "t": "2026-12-02T10:00:00Z", "x": "Who should I talk to?"},
                        {"f": OWNER_FULL, "t": "2026-12-02T11:00:00Z",
                         "x": "No need to be the middle man [other reacted :raised_hands:]"}]}
        out = self.build_one(row, self.judge(0.9, u=4, i=4, mine=0.9, tag="Acme", owes=0.1, act=0.1, last_promise=0.1))
        self.assertTrue(out["resolved"])
        self.assertIsNone(out["vip"])
        self.assertEqual(out["why"], "resolved")

    def test_resolved_vip_is_not_pinned(self):
        row = {"source": "slack", "account": "acme", "thread_id": "D0DANA",
               "url": "https://acme.slack.com/archives/D0DANA/p1796200000000100",
               "subject": "dm:dana", "from": "Dana Chen", "last_message_at": "2026-12-02T11:00:00Z",
               "turn": "me", "needs_reply": 0.9, "text": "Sent [other reacted :raised_hands:]",
               "full": [{"f": "Dana Chen", "t": "2026-12-02T10:00:00Z", "x": "Can you send it?"},
                        {"f": OWNER_FULL, "t": "2026-12-02T11:00:00Z", "x": "Sent [other reacted :raised_hands:]"}]}
        out = self.build_one(row, self.judge(0.9, u=2, i=4, mine=0.2, tag="Acme", owes=0.1, act=0.1))
        self.assertTrue(out["resolved"])
        self.assertIsNone(out["vip"])
        self.assertLess(out["score"], 90)

    def test_owner_mail_reply_is_resolved(self):
        row = {"source": "mail", "account": OWNER_MAIL, "thread_id": "renewal-1",
               "url": f"https://mail.superhuman.com/{OWNER_MAIL}/thread/renewal-1", "subject": "Vendor renewal",
               "from": PARTNER_MAIL, "last_message_at": "2026-12-02T11:00:00Z", "turn": "them",
               "full": [{"f": PARTNER_MAIL, "t": "2026-12-01T10:00:00Z", "x": "Please renew"},
                        {"f": OWNER_MAIL, "t": "2026-12-02T11:00:00Z", "x": "Renewal sent"}]}
        out = self.build_one(row, self.judge(0.85, owes=0.1, act=0.1))
        self.assertTrue(out["resolved"])
        self.assertEqual(out["why"], "resolved")

    def test_open_promise_is_not_resolved(self):
        row = {"source": "slack", "account": "acme", "thread_id": "D0SAM2",
               "url": "https://acme.slack.com/archives/D0SAM2/p1796200000000100",
               "subject": "dm:Sam Patel", "from": "Sam Patel", "last_message_at": "2026-12-02T11:00:00Z",
               "turn": "them", "text": f"{OWNER}: will respond in a bit | Sam: Sure no worries",
               "full": [{"f": OWNER_FULL, "t": "2026-12-02T09:00:00Z", "x": "will respond in a bit"},
                        {"f": "Sam Patel", "t": "2026-12-02T11:00:00Z", "x": "Sure no worries"}]}
        out = self.build_one(row, self.judge(0.2, own_promise=0.8, owes=0.75, act=0.1, last_promise=0.1))
        self.assertFalse(out["resolved"])
        promised = dict(row, thread_id="D0SAM3", last_message_at="2026-12-02T11:30:00Z")
        out = self.build_one(promised, self.judge(0.9, own_promise=0.8, owes=0.1, act=0.1, last_promise=0.8))
        self.assertFalse(out["resolved"])

    def test_non_conversational_sources_never_auto_resolve(self):
        rows = [
            {"source": "fireflies", "account": "fireflies", "thread_id": "f1", "subject": "Call", "from": "Dana",
             "last_message_at": "2026-12-02T10:00:00Z", "turn": "them", "text": "done",
             "full": [{"f": "Dana", "t": "2026-12-02T10:00:00Z", "x": "done"}]},
            {"source": "todo", "account": "todo", "thread_id": "t1", "subject": "Send report", "from": "Taylor",
             "last_message_at": "2026-12-02T10:00:00Z", "turn": "them", "text": "done",
             "full": [{"f": "Taylor", "t": "2026-12-02T10:00:00Z", "x": "done"}]},
            {"source": "hypertask", "account": "hypertask", "thread_id": "task-1", "subject": "Task", "from": "Taylor",
             "last_message_at": "2026-12-02T10:00:00Z", "turn": "them", "text": "done",
             "full": [{"f": "Taylor", "t": "2026-12-02T10:00:00Z", "x": "done"}]},
        ]
        judged = {}
        for row in rows:
            row["id"] = f"{row['account']}/{row['thread_id']}"
            judged[row["id"]] = self.judge(0.95, owes=0.0, act=0.0)
        out = prio.build(rows, judged, NOW, TODAY)
        self.assertEqual({r["source"]: r["resolved"] for r in out},
                         {"fireflies": False, "todo": False, "hypertask": False})


class IngestPayloadActions(ProfiledTest):
    def write(self, folder, name, data):
        with open(os.path.join(folder, name), "w") as handle:
            json.dump(data, handle)

    def test_resolved_topics_emit_deduped_archive_actions(self):
        with tempfile.TemporaryDirectory() as folder:
            self.write(folder, "ranked.json", {"items": []})
            self.write(folder, "labels.json", {"labels": [], "archive": []})
            self.write(folder, "priorities.json", {"items": [
                {"source": "slack", "account": "acme", "thread_id": "D0SAM", "subject": "dm:Sam",
                 "from": "Sam", "last_message_at": "2026-12-02T11:00:00Z", "score": 10, "tag": "Other",
                 "resolved": True},
                {"source": "slack", "account": "acme", "thread_id": "D0SAM", "subject": "dm:Sam",
                 "from": "Sam", "last_message_at": "2026-12-02T11:00:00Z", "score": 10, "tag": "Other",
                 "resolved": True},
                {"source": "mail", "account": OWNER_MAIL, "thread_id": "renewal-1", "subject": "Renewal",
                 "from": PARTNER_MAIL, "last_message_at": "2026-12-02T11:00:00Z", "score": 52,
                 "tag": "Acme", "resolved": False},
            ]})
            data = ingest_triage_web.payload(folder)
        archives = [a for a in data["actions"] if a["kind"] == "archive"]
        self.assertEqual(len(archives), 1)
        self.assertEqual(archives[0]["account"], "acme")
        self.assertEqual(archives[0]["thread_id"], "D0SAM")
        self.assertTrue(archives[0]["at"])
        self.assertEqual([t["thread_id"] for t in data["topics"]], ["D0SAM", "D0SAM", "renewal-1"])


class ThreadOnlyClient:
    def __init__(self, threads):
        self.by_id = threads
        self.limits = {}

    def thread(self, account, thread_id, limit=4):
        self.limits[thread_id] = limit
        found = self.by_id[thread_id]
        if isinstance(found, Exception):
            raise found
        shown = found[-limit:]
        return {"labels": sorted({label for labels in shown for label in labels}),
                "messages": [{"labels": labels} for labels in shown], "truncated": len(found) > limit}


class InboxClient(ThreadOnlyClient):
    def __init__(self, threads, listed=(), error=None):
        super().__init__(threads)
        self.listed, self.error = listed, error

    def threads(self, account, labels, limit, start_date=None, pages=1):
        if self.error:
            raise self.error
        return [{"thread_id": t} for t in self.listed]


REPLIED = [["INBOX"], ["SENT"]]
ARCHIVED = [["SENT"], ["IMPORTANT"]]


def mail_row(thread_id):
    return {"source": "mail", "account": OWNER_MAIL, "thread_id": thread_id, "subject": thread_id, "from": PARTNER_MAIL,
            "last_message_at": "2026-12-02T11:00:00Z", "noise": 0.1, "score": 50.0}


class InboxCheck(ProfiledTest):
    def split(self, client, *thread_ids):
        kept, archived = prio.partition_archived([mail_row(t) for t in thread_ids], client)
        return [x["thread_id"] for x in kept], [x["thread_id"] for x in archived]

    def test_listed_threads_are_kept_without_a_lookup(self):
        client = InboxClient({"gone": ARCHIVED}, listed=["listed"])
        self.assertEqual(self.split(client, "listed", "gone"), (["listed"], ["gone"]))
        self.assertEqual(client.limits, {"gone": 20})

    def test_replied_thread_missing_from_the_list_is_kept(self):
        for client in (InboxClient({"replied": REPLIED}), ThreadOnlyClient({"replied": REPLIED}),
                       InboxClient({"replied": REPLIED}, error=superhuman.SuperhumanError("list failed"))):
            with self.subTest(client=type(client).__name__):
                self.assertEqual(self.split(client, "replied"), (["replied"], []))
                self.assertEqual(client.limits, {"replied": 20})

    def test_uncertain_threads_are_kept(self):
        client = InboxClient({"error": superhuman.SuperhumanError("HTTP 500"), "long": [["INBOX"]] + [["SENT"]] * 20})
        self.assertEqual(self.split(client, "error", "long"), (["error", "long"], []))

    def test_still_in_inbox_returns_the_kept_rows_of_every_source(self):
        chat = {"source": "slack", "account": "acme", "thread_id": "D0SAM"}
        rows = [chat, mail_row("replied"), mail_row("gone")]
        self.assertEqual(prio.still_in_inbox(rows, InboxClient({"replied": REPLIED, "gone": ARCHIVED})), rows[:2])

    def test_merge_sends_archived_mail_as_an_archive_action(self):
        event = {"source": "calendar", "account": OWNER_MAIL, "thread_id": "event-1", "subject": "Planning", "from": "Sam",
                 "last_message_at": "2026-12-03T09:00:00Z", "end": "2026-12-03T10:00:00Z", "why": "meeting", "noise": 0.0, "score": 0.0}
        with tempfile.TemporaryDirectory() as folder:
            for name, data in (("ranked.json", {"items": [mail_row("replied"), mail_row("gone"), event]}),
                               ("prio-judge-0.txt", {"items": [{"id": f"{OWNER_MAIL}/{t}", "u": 1, "i": 1} for t in ("replied", "gone")]})):
                with open(os.path.join(folder, name), "w") as handle:
                    json.dump(data, handle)
            client = InboxClient({"replied": REPLIED, "gone": ARCHIVED})
            with mock.patch.object(superhuman, "Client", lambda: client), mock.patch.object(sys, "argv", ["prio.py", "merge", folder]):
                prio.main()
            with open(os.path.join(folder, "priorities.json")) as handle:
                priorities = json.load(handle)
            data = ingest_triage_web.payload(folder)
        self.assertEqual([t["thread_id"] for t in data["topics"]], ["replied", "event-1"])
        self.assertEqual([(a["account"], a["thread_id"]) for a in data["actions"] if a["kind"] == "archive"], [(OWNER_MAIL, "gone")])
        self.assertIn("2026-12-03T09:00:00Z to 2026-12-03T10:00:00Z", priorities["items"][1]["text"])


if __name__ == "__main__":
    unittest.main()
