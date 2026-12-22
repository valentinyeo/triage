import json
import os
import sys
import tempfile
import time
import unittest
from datetime import date, datetime, timezone
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import collect
import fireflies
import ingest_triage_web
import meeting_notes
import prio
import profile

HERE = os.path.dirname(os.path.abspath(__file__))
CASES_PATH = os.path.join(HERE, "eval_cases.json")
NOW = datetime(2026, 12, 2, 12, tzinfo=timezone.utc)
TODAY = date(2026, 12, 2)
SLACK = "https://acme.slack.com/archives"
ROW_KEYS = ("source", "account", "thread_id", "url", "subject", "from", "last_message_at", "unread", "text", "full",
            "mention", "needs_reply", "top_level", "reply_to_me", "turn", "due")
BUDGET = 1.0
TEST_PROFILE = dict(
    profile.DEFAULT_PROFILE,
    accounts=["alex@acme.example", "alex@work.example"],
    owner_name="Alex",
    owner_full_name="Alex Morgan",
    my_names=["Alex Morgan", "Alex"],
    my_slack_ids=["U01OWNER"],
    mine_projects=["acme"],
    vip_pattern=r"\b(alice|bob|sam)\b",
    focus_channels=["C01FOCUS"],
)


def cases():
    with open(CASES_PATH) as handle:
        return json.load(handle)


def row_of(spec):
    return {key: spec[key] for key in ROW_KEYS if key in spec}


def scored_rows(case):
    rows, judged = [], {}
    for spec in case["input"]["rows"]:
        row = row_of(spec)
        row.setdefault("account", "acme")
        row.setdefault("turn", "me")
        row["id"] = f"{row['account']}/{row['thread_id']}"
        rows.append(row)
        judged[row["id"]] = {"u": 2, "i": 2, "mine": 1, "tag": "Work"}
        judged[row["id"]].update(spec.get("judged") or {})
    out = prio.build(rows, judged, NOW, TODAY)
    return [row for row in out if not row.get("rate")]


def stamp(ts):
    return datetime.fromtimestamp(float(ts), timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def cli_row(spec):
    channel, name, ts = spec["channel"], spec.get("name", "shop"), spec["ts"]
    link = f"{SLACK}/{channel}/p{ts.replace('.', '')}"
    if spec.get("permalink_ts"):
        link += f"?thread_ts={spec['permalink_ts']}"
    return {"channel": {"channel": channel, "name": name, "workspace": "acme"}, "kind": spec.get("kind", "channel"),
            "sender": spec.get("sender", "Alice"), "text": spec.get("text", ""), "time_utc": stamp(ts),
            "permalink": link,
            "message": {"ts": ts, "thread_ts": spec.get("thread_ts", ""), "user": "U0OTHER", "text": spec.get("text", "")}}


def check_meeting_tasks(case):
    expect = case["expect"]
    tasks = meeting_notes.valentin_tasks(case["input"]["body"])
    assert tasks == expect["tasks"], f"tasks {tasks}"
    if "noise" in expect:
        noise = meeting_notes.ignored_answers()["noise"]["p"]
        assert noise == expect["noise"], f"noise {noise}"
    return f"tasks={len(tasks)}"


def check_scored(case):
    expect = case["expect"]
    out = scored_rows(case)
    found = [(row["source"], row["thread_id"]) for row in out]
    assert len(out) == expect.get("rows", 1), f"rows {found}"
    if "sources" in expect:
        assert sorted(row["source"] for row in out) == sorted(expect["sources"]), f"sources {found}"
    if not out:
        return "rows=0"
    row = out[0]
    if "vip" in expect:
        assert bool(row.get("vip")) is expect["vip"], f"vip {row.get('vip')}"
    if "turn" in expect:
        assert row["turn"] == expect["turn"], f"turn {row['turn']}"
    if "due" in expect:
        assert row["due"] == expect["due"], f"due {row['due']}"
    if "min_score" in expect:
        assert row["score"] >= expect["min_score"], f"score {row['score']}"
    if "max_score" in expect:
        assert row["score"] < expect["max_score"], f"score {row['score']}"
    return f"rows={len(out)} score={row['score']} vip={bool(row.get('vip'))} turn={row['turn']}"


def check_slack_threads(case):
    keys = sorted(collect.slack_groups([cli_row(spec) for spec in case["input"]["messages"]]))
    assert keys == sorted(case["expect"]["keys"]), f"keys {keys}"
    return f"threads={len(keys)}"


def check_chat_collapse(case):
    expect = case["expect"]
    out = prio.one_per_chat([row_of(spec) for spec in case["input"]["rows"]])
    assert len(out) == expect["rows"], f"rows {len(out)}"
    if "full_texts" in expect:
        said = sorted(message["x"] for row in out for message in row.get("full") or [])
        assert said == sorted(expect["full_texts"]), f"full {said}"
    return f"rows={len(out)}"


def check_own_tasks(case):
    tasks = [list(task) for task in fireflies.own_tasks(case["input"]["action_items"])]
    assert tasks == case["expect"]["tasks"], f"tasks {tasks}"
    return f"tasks={len(tasks)}"


def check_hypertask_due(case):
    handle = tempfile.NamedTemporaryFile("w", suffix=".json", delete=False)
    try:
        json.dump(case["input"]["tasks"], handle)
        handle.close()
        rows = prio.hypertask_due(handle.name)
    finally:
        os.unlink(handle.name)
    keys = sorted(f"{row['account']}/{row['thread_id']}" for row in rows)
    assert keys == sorted(case["expect"]["keys"]), f"keys {keys}"
    return f"rows={len(rows)}"


def check_category(case):
    found = ingest_triage_web.category(case["input"]["value"])
    assert found == case["expect"]["category"], f"category {found}"
    assert found in ingest_triage_web.CATEGORIES, f"outside allow-list {found}"
    return f"category={found}"


def check_direct(case):
    found = [prio.direct(row_of(spec)) for spec in case["input"]["rows"]]
    assert found == case["expect"]["direct"], f"direct {found}"
    return f"direct={found}"


CHECKS = {"meeting_tasks": check_meeting_tasks, "scored": check_scored, "slack_threads": check_slack_threads,
          "chat_collapse": check_chat_collapse, "own_tasks": check_own_tasks, "hypertask_due": check_hypertask_due,
          "category": check_category, "direct": check_direct}


class GoldenCases(unittest.TestCase):
    def setUp(self):
        patcher = mock.patch.object(profile, "load_profile", lambda path=None: dict(TEST_PROFILE))
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_thirty_cases(self):
        self.assertEqual(len(cases()), 30)

    def test_every_case_matches_the_real_ranking_code(self):
        loaded = cases()
        started = time.monotonic()
        for case in loaded:
            with self.subTest(case=case["id"]):
                CHECKS[case["kind"]](case)
        elapsed = time.monotonic() - started
        self.assertLess(elapsed, BUDGET, f"suite took {elapsed:.3f}s")


def main():
    loaded = cases()
    failures = []
    started = time.monotonic()
    with mock.patch.object(profile, "load_profile", lambda path=None: dict(TEST_PROFILE)):
        for case in loaded:
            try:
                note = CHECKS[case["kind"]](case)
            except Exception as problem:
                failures.append(case["id"])
                print(f"FAIL {case['id']} {case['title']}: {type(problem).__name__}: {problem}")
                continue
            print(f"PASS {case['id']} {note} {case['title']}")
    elapsed = time.monotonic() - started
    print(f"{len(loaded) - len(failures)}/{len(loaded)} cases passed in {elapsed:.3f}s")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
