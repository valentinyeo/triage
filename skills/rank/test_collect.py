import json
import os
import sys
import tempfile
import unittest
from datetime import date, datetime, timezone
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import collect
import identities
import judge_main
import prio
import prio_jev
import profile

FLOOR = 1796000000.0
GROWTH = {"channel": "C01GROWTH", "name": "growth", "workspace": "acme"}
TEAM = {"channel": "C01TEAM", "name": "team-updates", "workspace": "acme"}
DM = {"channel": "D01SAM", "name": "dm:Sam", "workspace": "acme"}
LINK = "https://acme.slack.com/archives"
NOW = datetime(2026, 12, 2, 12, tzinfo=timezone.utc)
TODAY = date(2026, 12, 2)
FOCUS_CHANNEL = "C01FOCUS"
ACME_MAIL = "alex@acme.example"
WORK_MAIL = "alex@work.example"
TEST_PROFILE = dict(
    profile.DEFAULT_PROFILE,
    accounts=[ACME_MAIL, WORK_MAIL],
    owner_name="Alex",
    owner_full_name="Alex Morgan",
    my_names=["Alex Morgan", "Alex"],
    my_slack_ids=["U01OWNER"],
    mine_projects=["acme"],
    vip_pattern=r"\b(alice|bob|sam)\b",
    focus_channels=[FOCUS_CHANNEL],
)


def message(channel, ts, sender="Alice", text="hello", root=None, kind="channel", user="U0OTHER"):
    stamp = datetime.fromtimestamp(float(ts), timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    link = f"{LINK}/{channel['channel']}/p{ts.replace('.', '')}" + (f"?thread_ts={root}&cid={channel['channel']}" if root else "")
    return {"channel": channel, "kind": kind, "sender": sender, "text": text, "permalink": link, "time_utc": stamp,
            "message": {"ts": ts, "thread_ts": "", "user": user, "text": text}}


def mine(rows):
    collect.run = lambda args: json.dumps(rows)
    collect.muted_channels = lambda: set()
    return collect.slack_mine("acme", FLOOR)


class ProfileTestCase(unittest.TestCase):
    def setUp(self):
        patcher = mock.patch.object(profile, "load_profile", lambda path=None: dict(TEST_PROFILE))
        patcher.start()
        self.addCleanup(patcher.stop)


class SlackThreads(ProfileTestCase):
    def test_same_day_different_threads_stay_apart(self):
        out = mine([
            message(GROWTH, "1796219300.000100", root="1796219212.388479", text="design review notes"),
            message(GROWTH, "1796219400.000200", root="1796210000.000001", text="ad spend is up"),
        ])
        self.assertEqual(sorted(out), ["C01GROWTH-1796210000.000001", "C01GROWTH-1796219212.388479"])

    def test_mention_stays_in_its_thread(self):
        out = mine([
            message(GROWTH, "1796219300.000100", root="1796219212.388479", text="flight lands at 9"),
            message(GROWTH, "1796219500.000300", root="1796219212.388479", sender="Sam", text="@Alex can you check?"),
        ])
        self.assertEqual(list(out), ["C01GROWTH-1796219212.388479"])
        self.assertEqual(out["C01GROWTH-1796219212.388479"]["message_count"], 2)
        self.assertTrue(out["C01GROWTH-1796219212.388479"]["mention"])

    def test_root_joins_its_replies(self):
        out = mine([
            message(GROWTH, "1796219212.388479", text="root post"),
            message(GROWTH, "1796219250.000100", text="another post right after"),
            message(GROWTH, "1796219300.000100", root="1796219212.388479", sender="Sam", text="reply"),
        ])
        self.assertEqual(out["C01GROWTH-1796219212.388479"]["message_count"], 2)
        self.assertEqual(out["C01GROWTH-1796219250.000100"]["message_count"], 1)

    def test_standalone_posts_hours_apart_stay_apart(self):
        out = mine([
            message(TEAM, "1796200000.000100", text="morning update"),
            message(TEAM, "1796212000.000200", sender="Sam", text="unrelated later post"),
            message(TEAM, "1796230000.000300", text="evening update"),
        ])
        self.assertEqual(sorted(out), ["C01TEAM-1796200000.000100", "C01TEAM-1796212000.000200", "C01TEAM-1796230000.000300"])
        self.assertTrue(all(row["top_level"] for row in out.values()))

    def test_same_sender_burst_is_one_item(self):
        out = mine([
            message(TEAM, "1796200000.000100", text="order one"),
            message(TEAM, "1796200300.000200", text="order two"),
        ])
        self.assertEqual(list(out), ["C01TEAM-1796200000.000100"])

    def test_direct_message_is_one_conversation(self):
        out = mine([
            message(DM, "1796200000.000100", sender="Sam", kind="dm", text="hi"),
            message(DM, "1796230000.000200", sender="Sam", kind="dm", text="still there?"),
        ])
        self.assertEqual(list(out), ["D01SAM"])
        self.assertEqual(out["D01SAM"]["message_count"], 2)

    def test_muted_channel_key_still_names_the_channel(self):
        out = mine([message(GROWTH, "1796219300.000100", root="1796219212.388479")])
        self.assertEqual(next(iter(out)).split("-")[0], "C01GROWTH")


def judged_row(source, thread_id, url, at, **extra):
    row = {"source": source, "account": "todo" if source == "todo" else "acme", "thread_id": thread_id, "url": url,
           "subject": "Send the report", "from": "Carol", "last_message_at": at, "turn": "me", "full": [{"f": "Carol", "t": at, "x": "report"}]}
    row.update(extra)
    row["id"] = f"{row['account']}/{thread_id}"
    return row


def build(rows, judged=None):
    answers = {x["id"]: {"u": 2, "i": 2, "mine": 1, "tag": "Work"} for x in rows}
    for key, value in (judged or {}).items():
        answers[key].update(value)
    return prio.build(rows, answers, NOW, TODAY)


def only(rows, source):
    return next(r for r in rows if r["source"] == source)


class SingleIncidents(ProfileTestCase):
    def test_separate_emails_stay_separate(self):
        rows = [
            judged_row("mail", "loom-declined", "", "2026-12-02T08:00:00Z", subject="Your Loom payment was declined",
                       **{"from": "Atlassian <billing@atlassian.com>"}),
            judged_row("mail", "actions-quota", "", "2026-12-02T09:00:00Z", subject="GitHub Actions quota reached",
                       **{"from": "GitHub <noreply@github.com>"}),
        ]
        out = build(rows)
        self.assertEqual(sorted((r["source"], r["thread_id"]) for r in out), [("mail", "actions-quota"), ("mail", "loom-declined")])
        self.assertTrue(all(not r.get("members") for r in out))
        self.assertEqual({r["pid"] for r in out}, {prio.short_id("acme/loom-declined"), prio.short_id("acme/actions-quota")})

    def test_slack_threads_in_one_channel_stay_separate(self):
        rows = [
            judged_row("slack", "C01SHOP-1796200000.000100", f"{LINK}/C01SHOP/p1796200000000100", "2026-12-02T08:00:00Z", subject="#shop"),
            judged_row("slack", "C01SHOP-1796210000.000200", f"{LINK}/C01SHOP/p1796210000000200", "2026-12-02T09:00:00Z", subject="#shop"),
        ]
        out = build(rows)
        self.assertEqual(sorted((r["source"], r["thread_id"]) for r in out),
                         [("slack", "C01SHOP-1796200000.000100"), ("slack", "C01SHOP-1796210000.000200")])


class TodoCopies(ProfileTestCase):
    def test_todo_from_same_thread_is_dropped(self):
        rows = [
            judged_row("slack", "C01GROWTH-1796219212.388479", f"{LINK}/C01GROWTH/p1796220400000000?thread_ts=1796219212.388479", "2026-12-02T10:06:40Z"),
            judged_row("todo", "todo-abc", f"{LINK}/C01GROWTH/p1796220364077339?thread_ts=1796219212.388479", "2026-12-02T10:06:04Z", due="2026-12-03"),
            judged_row("mail", "m1", "", "2026-12-01T09:00:00Z"),
        ]
        out = build(rows)
        self.assertEqual(sorted(r["source"] for r in out), ["mail", "slack"])
        self.assertEqual(only(out, "slack")["due"], "2026-12-03")

    def test_dropped_todo_keeps_the_open_promise(self):
        rows = [
            judged_row("slack", "C01GROWTH-1796219212.388479", f"{LINK}/C01GROWTH/p1796220364077339?thread_ts=1796219212.388479", "2026-12-02T10:06:04Z",
                       turn="them", **{"from": "Alex Morgan"}),
            judged_row("todo", "todo-abc", f"{LINK}/C01GROWTH/p1796220364077339?thread_ts=1796219212.388479", "2026-12-02T10:06:04Z", due="2026-12-03"),
            judged_row("mail", "m1", "", "2026-12-01T09:00:00Z", turn="them"),
        ]
        out = build(rows)
        self.assertEqual(sorted(r["source"] for r in out), ["mail", "slack"])
        slack = only(out, "slack")
        self.assertEqual((slack["turn"], slack["due"]), ("me", "2026-12-03"))
        self.assertGreater(slack["act"], 0)

    def test_standalone_todo_is_kept(self):
        rows = [
            judged_row("slack", "C01GROWTH-1796219212.388479", f"{LINK}/C01GROWTH/p1796220400000000?thread_ts=1796219212.388479", "2026-12-02T10:06:40Z"),
            judged_row("todo", "todo-def", f"{LINK}/C01GROWTH/p1796100000000000", "2026-12-01T00:53:20Z"),
        ]
        out = build(rows)
        self.assertEqual(sorted(r["source"] for r in out), ["slack", "todo"])


def alice_dm(text, needs_reply):
    return judged_row("slack", "D01ALICE", f"{LINK}/D01ALICE/p1796205600000000", "2026-12-02T10:00:00Z", subject="dm:alice", text=text,
                      needs_reply=needs_reply, full=[{"f": "Alice Carter", "t": "2026-12-02T10:00:00Z", "x": text}], **{"from": "Alice Carter"})


def focus_channel_row(ts, text, needs_reply, **extra):
    at = datetime.fromtimestamp(float(ts), timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    return judged_row("slack", f"{FOCUS_CHANNEL}-{ts}", f"{LINK}/{FOCUS_CHANNEL}/p{ts.replace('.', '')}", at, subject="#team-updates", text=text,
                      needs_reply=needs_reply, full=[{"f": "Alice Carter", "t": at, "x": text}], **dict({"from": "Alice Carter"}, **extra))


class VipGate(ProfileTestCase):
    def test_vip_laugh_is_not_pinned(self):
        row = alice_dm("Hahahahha ", 0.16)
        out = build([row], judged={row["id"]: {"u": 1.4, "i": 0.9, "mine": 0.42, "act": 0.30, "owes": 0.15}})
        self.assertIsNone(out[0]["vip"])
        self.assertLess(out[0]["score"], 40)

    def test_vip_question_is_pinned_to_now(self):
        row = alice_dm("Can you send me the investor deck before the call?", 0.85)
        loud = judged_row("mail", "urgent", "", "2026-12-02T11:00:00Z", subject="Contract renewal")
        out = build([row, loud], judged={row["id"]: {"u": 1.4, "i": 0.9, "mine": 0.42, "act": 0.85, "owes": 0.15},
                                         loud["id"]: {"u": 4, "i": 4}})
        self.assertEqual(out[0]["thread_id"], "D01ALICE")
        self.assertIsNotNone(out[0]["vip"])
        self.assertGreaterEqual(out[0]["score"], 90)

    def test_focus_channel_posts_for_others_are_not_pinned(self):
        dan = focus_channel_row("1796202000.000100", "@Dan please lower the paid budgets for the weekend", 0.17)
        fyi = focus_channel_row("1796205600.000200", "Heads up, I am back on stable internet", 0.10)
        out = build([dan, fyi], judged={dan["id"]: {"act": 0.25, "mine": 0.18}, fyi["id"]: {"act": 0.19, "mine": 0.23}})
        self.assertEqual(len(out), 2)
        for row in out:
            self.assertIsNone(row["vip"])
            self.assertLess(row["score"], 90)

    def test_focus_channel_vip_request_is_pinned_after_a_teammate_reply(self):
        ask = focus_channel_row("1796205600.000300", "Carol: on it too", 0.8, **{"from": "Carol"})
        ask["full"] = [{"f": "Alice Carter", "t": "2026-12-02T06:00:00Z", "x": "Can you split the paid budgets by market before tonight?"},
                       {"f": "Carol", "t": "2026-12-02T06:05:00Z", "x": "on it too"}]
        out = build([ask], judged={ask["id"]: {"act": 0.8, "mine": 0.9}})
        self.assertIsNotNone(out[0]["vip"])
        self.assertEqual(out[0]["from"], "Alice Carter")
        self.assertGreaterEqual(out[0]["score"], 90)

    def recap(self, said="@Carol did the export finish? gotit", needs_reply=0.11, **extra):
        row = focus_channel_row("1796205600.000400", "Carol: on it", needs_reply,
                                **dict({"from": "Carol", "why": "person waiting", "mention": False, "reply_to_me": False}, **extra))
        row["full"] = [{"f": "Standup Bot", "t": "2026-12-02T08:00:00Z", "x": "Alex: send the report, push the fix\nCarol: run the export"},
                       {"f": "Alice Carter", "t": "2026-12-02T09:55:00Z", "x": said}, {"f": "Carol", "t": "2026-12-02T10:00:00Z", "x": "on it"}]
        return row

    def ranked(self, row, **answers):
        return build([row], judged={row["id"]: dict({"act": 0.9, "mine": 0.9, "owes": 0.8}, **answers)})[0]

    def test_vip_chat_with_a_teammate_under_a_recap_is_not_pinned(self):
        out = self.ranked(self.recap())
        self.assertIsNone(out["vip"])
        self.assertEqual(out["score"], prio.combined(2, 2, 0.9))
        self.assertEqual(out["why"], "action for you")

    def test_vip_post_that_addresses_the_owner_is_still_pinned(self):
        for row in (self.recap(mention=True), self.recap(reply_to_me=True), self.recap("Alex, is the report out?"), self.recap(needs_reply=0.5)):
            with self.subTest(row=row):
                self.assertIsNotNone(self.ranked(row)["vip"])

    def test_waiting_label_follows_the_answers(self):
        quiet = {"act": 0.2, "owes": 0.1}
        for why, needs_reply, answers, expected in (
                ("person waiting", 0.11, {"act": 0.5, "owes": 0}, "action for you"),
                ("person waiting", 0.11, {"act": 0.1, "owes": 0.6}, "action for you"),
                ("person waiting", 0.11, quiet, "update"),
                ("person waiting · client", 0.11, quiet, "update · client"),
                ("update", 0.11, {}, "action for you"),
                ("client update", 0.11, {}, "client update"),
                ("person waiting", 0.5, quiet, "person waiting"),
                ("person waiting", 0.11, dict(quiet, resolved=0.9), "resolved")):
            with self.subTest(why=why, answers=answers):
                self.assertEqual(self.ranked(self.recap(why=why, needs_reply=needs_reply), **answers)["why"], expected)

    def test_judge_says_person_waiting_only_when_a_reply_is_needed(self):
        waiting = {"category": {"value": "person_waiting"}}
        self.assertEqual(judge_main.why(dict(waiting, needs_reply={"p": 0.11})), "update")
        self.assertEqual(judge_main.why(dict(waiting, needs_reply={"p": 0.11}, client={"p": 0.9})), "client")
        self.assertEqual(judge_main.why(dict(waiting, needs_reply={"p": 0.5})), "person waiting")


def inbox(*notes):
    return json.dumps({"user_notifications": list(notes)})


def note(task, said, at="2026-12-02T10:00:00Z", who="Carol"):
    return {"taskId": task, "type": "CommentAdded", "createdAt": at, "seen": False, "comment": {"text": said},
            "fromUser": {"displayName": who}, "projectId": 2060, "task": {"title": f"Task {task}", "ticketNumber": task}}


class HypertaskAccounts(ProfileTestCase):
    def setUp(self):
        super().setUp()
        self.saved = (collect.run, getattr(collect, "HYPERTASK_PROFILES_DIR", None))
        self.root = tempfile.TemporaryDirectory()
        self.profiles = os.path.join(self.root.name, "profiles")
        collect.HYPERTASK_PROFILES_DIR = self.profiles
        self.calls = []

    def tearDown(self):
        collect.run, collect.HYPERTASK_PROFILES_DIR = self.saved
        self.root.cleanup()

    def profile(self, name):
        home = os.path.join(self.profiles, name)
        os.makedirs(os.path.join(home, ".hypertask"))
        with open(os.path.join(home, ".hypertask", "config.json"), "w") as handle:
            handle.write("{}")
        return home

    def answer(self, replies):
        def fake(args, env=None):
            home = (env or {}).get("HOME")
            self.calls.append((args, home))
            reply = replies[home]
            if isinstance(reply, Exception):
                raise reply
            return reply
        collect.run = fake

    def test_default_login_keeps_the_hypertask_account(self):
        os.makedirs(self.profiles)
        self.answer({None: inbox(note(42, "default comment"))})
        out = collect.hypertask()
        self.assertEqual([(r["account"], r["thread_id"]) for r in out], [("hypertask", "task-42")])
        self.assertEqual(self.calls, [(["hypertask", "--json", "inbox", "list"], None)])

    def test_missing_profiles_dir_behaves_like_today(self):
        self.answer({None: inbox(note(42, "default comment"), note(43, "other", at="2026-12-02T11:00:00Z"))})
        out = collect.hypertask()
        self.assertEqual([(r["account"], r["thread_id"]) for r in out], [("hypertask", "task-43"), ("hypertask", "task-42")])
        self.assertEqual(len(self.calls), 1)
        self.answer({None: RuntimeError("hypertask exit 1")})
        with self.assertRaises(RuntimeError):
            collect.hypertask()

    def test_extra_profile_runs_with_its_own_home_and_keeps_same_task_apart(self):
        home = self.profile(ACME_MAIL)
        self.answer({None: inbox(note(42, "default comment")), home: inbox(note(42, "acme comment"))})
        out = collect.hypertask()
        self.assertIn((["hypertask", "--json", "inbox", "list"], home), self.calls)
        self.assertEqual(sorted((r["account"], r["thread_id"]) for r in out), sorted([("hypertask", "task-42"), (ACME_MAIL, "task-42")]))
        self.assertEqual({r["account"]: r["text"] for r in out},
                         {"hypertask": "CommentAdded: default comment", ACME_MAIL: "CommentAdded: acme comment"})

    def test_prio_items_keep_both_accounts_with_their_own_text(self):
        home = self.profile(ACME_MAIL)
        self.answer({None: inbox(note(42, "default comment")), home: inbox(note(42, "acme comment"))})
        collected = collect.hypertask()
        folder = self.root.name
        with open(os.path.join(folder, "collected-hypertask.json"), "w") as handle:
            json.dump({"account": "hypertask", "error": None, "items": collected}, handle)
        ranked = [{"source": "hypertask", "account": r["account"], "thread_id": r["thread_id"], "subject": r["subject"],
                   "from": r["from"], "last_message_at": r["last_message_at"], "noise": 0.1} for r in collected]
        with open(os.path.join(folder, "ranked.json"), "w") as handle:
            json.dump({"items": ranked}, handle)
        out = {r["id"]: r for r in prio.items(folder)}
        self.assertEqual(sorted(out), sorted(["hypertask/task-42", f"{ACME_MAIL}/task-42"]))
        self.assertEqual(out["hypertask/task-42"]["text"], "CommentAdded: default comment")
        self.assertEqual(out[f"{ACME_MAIL}/task-42"]["text"], "CommentAdded: acme comment")
        self.assertEqual(out[f"{ACME_MAIL}/task-42"]["full"][0]["x"], "acme comment")

    def test_failing_profile_keeps_the_other_accounts(self):
        broken = self.profile(WORK_MAIL)
        home = self.profile(ACME_MAIL)
        self.answer({None: inbox(note(42, "default comment")), broken: RuntimeError("hypertask exit 1"), home: inbox(note(7, "acme comment"))})
        out = collect.hypertask()
        self.assertEqual(sorted((r["account"], r["thread_id"]) for r in out), sorted([("hypertask", "task-42"), (ACME_MAIL, "task-7")]))

    def test_all_accounts_failing_raises(self):
        home = self.profile(ACME_MAIL)
        self.answer({None: RuntimeError("hypertask exit 1"), home: ValueError("bad json")})
        with self.assertRaises(RuntimeError):
            collect.hypertask()

    def test_each_account_has_its_own_cap(self):
        home = self.profile(ACME_MAIL)
        noisy = [note(n, "ping", at=f"2026-12-02T10:{n % 60:02d}:{n // 60:02d}Z") for n in range(1, 80)]
        self.answer({None: inbox(*noisy), home: inbox(note(7, "acme comment", at="2026-11-01T10:00:00Z"))})
        out = collect.hypertask()
        self.assertEqual(sum(r["account"] == "hypertask" for r in out), collect.HYPERTASK_CAP)
        self.assertIn((ACME_MAIL, "task-7"), [(r["account"], r["thread_id"]) for r in out])

    def collected(self, *notes):
        self.answer({None: inbox(*notes)})
        return collect.hypertask()

    def test_mention_type_or_owner_name_sets_mention(self):
        typed = dict(note(1, "please look"), type="MentionedInComment")
        out = {r["thread_id"]: r["mention"] for r in self.collected(typed, note(2, "Alex, the price test is live"), note(3, "price test is live"))}
        self.assertEqual(out, {"task-1": True, "task-2": True, "task-3": False})

    def test_mention_survives_folding_in_either_order(self):
        older = dict(note(1, "please look", at="2026-12-01T10:00:00Z"), type="MentionedInComment")
        newer = note(1, "one more thing")
        for notes in ((older, newer), (newer, older)):
            with self.subTest(first=notes[0]["type"]):
                row = self.collected(*notes)[0]
                self.assertTrue(row["mention"])
                self.assertEqual((row["message_count"], row["last_message_at"]), (2, "2026-12-02T10:00:00Z"))

    def test_only_agent_notifications_are_bots(self):
        agent = dict(note(1, "done"), fromUser=None, fromAgent={"displayName": "Alice"})
        both = dict(note(2, "done"), fromAgent={"displayName": "Helper"})
        out = {r["thread_id"]: r["is_bot"] for r in self.collected(agent, both, note(3, "done"))}
        self.assertEqual(out, {"task-1": True, "task-2": False, "task-3": False})

    def test_url_points_at_the_comment_when_it_has_an_id(self):
        linked = dict(note(1, "hello"), comment={"id": 77, "text": "hello"})
        out = {r["thread_id"]: r["url"] for r in self.collected(linked, note(2, "hello"))}
        self.assertEqual(out, {"task-1": "https://app.hypertask.ai/detail/project-2060/1#comment-77",
                               "task-2": "https://app.hypertask.ai/detail/project-2060/2"})

    def ranked_vip(self, notification, **answers):
        rows = self.collected(notification)
        folder = self.root.name
        with open(os.path.join(folder, "collected-hypertask.json"), "w") as handle:
            json.dump({"items": rows}, handle)
        with open(os.path.join(folder, "ranked.json"), "w") as handle:
            json.dump({"items": [{k: r[k] for k in ("source", "account", "thread_id", "url", "subject", "from", "last_message_at")} for r in rows]}, handle)
        items = prio.items(folder)
        return build(items, judged={x["id"]: dict({"act": 0.3, "know": 0.7}, **answers) for x in items})[0]["vip"]

    def test_vip_inbox_message_is_pinned_for_fourteen_days(self):
        update = note(1, "The office address changed", at="2026-11-19T10:00:00Z", who="Alice Carter")
        self.assertIsNotNone(self.ranked_vip(update))
        self.assertIsNotNone(self.ranked_vip(dict(update, type="MentionedInComment"), know=0.1))
        self.assertIsNotNone(self.ranked_vip(update, know=0.1, act=0.8))
        self.assertIsNone(self.ranked_vip(update, know=0.1))
        self.assertIsNone(self.ranked_vip(dict(update, createdAt="2026-11-12T10:00:00Z")))

    def test_agents_resolved_threads_and_other_senders_are_not_pinned(self):
        update = dict(note(1, "The office address changed", who="Alice Carter"), type="MentionedInComment")
        self.assertIsNotNone(self.ranked_vip(update))
        self.assertIsNone(self.ranked_vip(dict(update, fromUser=None, fromAgent={"displayName": "Alice Carter"})))
        self.assertIsNone(self.ranked_vip(update, resolved=0.9))
        self.assertIsNone(self.ranked_vip(dict(update, fromUser={"displayName": "Carol"})))

    def test_due_tasks_keep_their_account(self):
        path = os.path.join(self.root.name, "hypertask-due.json")
        with open(path, "w") as handle:
            json.dump([{"id": 42, "dueDate": "2026-12-04", "title": "Default task"},
                       {"id": 42, "dueDate": "2026-12-05", "title": "Acme task", "triage_account": ACME_MAIL}], handle)
        out = prio.hypertask_due(path)
        self.assertEqual([(r["account"], r["thread_id"], r["due"]) for r in out],
                         [("hypertask", "task-42", "2026-12-04"), (ACME_MAIL, "task-42", "2026-12-05")])


class OneRowPerItem(ProfileTestCase):
    def test_build_emits_each_item_once(self):
        rows = [judged_row("mail", f"m{n}", "", f"2026-12-0{n}T09:00:00Z") for n in (1, 2, 3)]
        out = build(rows)
        self.assertEqual(sorted((r["source"], r["thread_id"]) for r in out), [("mail", "m1"), ("mail", "m2"), ("mail", "m3")])
        self.assertEqual(len({r["pid"] for r in out}), 3)
        self.assertFalse(any("rate" in r or "unc" in r for r in out))


class MyEmails(unittest.TestCase):
    def test_every_rank_module_derives_its_addresses_from_profile(self):
        with tempfile.TemporaryDirectory() as folder:
            path = os.path.join(folder, "rank-profile.json")
            with open(path, "w") as handle:
                json.dump(TEST_PROFILE, handle)
            with mock.patch.dict(os.environ, {"TRIAGE_RANK_PROFILE": path}):
                emails = set(TEST_PROFILE["accounts"])
                self.assertEqual(set(identities.accounts()), emails)
                self.assertEqual(judge_main.my_emails(), emails)
                self.assertEqual(prio_jev.prio_me(), emails)
                self.assertEqual(prio.my_identities(), emails | {"Alex Morgan", "Alex"})
                self.assertTrue(prio.is_me("Alex Morgan"))
                self.assertFalse(emails & {"Alex Morgan", "Alex"})


if __name__ == "__main__":
    unittest.main()
