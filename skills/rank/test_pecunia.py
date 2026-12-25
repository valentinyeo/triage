import contextlib
import io
import json
import os
import sys
import tempfile
import threading
import unittest
from datetime import date, datetime, timezone
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import ingest_triage_web
import pecunia
import prio
import prio_jev
import summarize

NOW = datetime(2026, 12, 2, 12, 0, tzinfo=timezone.utc)
TODAY = date(2026, 12, 2)
TEST_PROFILE = {"accounts": [], "owner_name": "Alex", "account_tags": {}}
AUTH = {"PECUNIA_TRIAGE_TOKEN": "dummy", "PECUNIA_ACCESS_CLIENT_ID": "demo-id", "PECUNIA_ACCESS_CLIENT_SECRET": "demo-pass"}


def raw(case_id="c1", **extra):
    row = {"id": case_id, "title": "Pay the Acme Tax bill", "body": "The bill is open.", "url": "https://finance.example.com/cases/c1",
           "occurred_at": "2026-12-01T09:00:00Z", "due": "2026-12-20T00:00:00Z", "urgency": "now", "account": "Acme Tax", "tag": "Finance"}
    row.update(extra)
    return row


def ranked(*raws, judged=None):
    rows = [pecunia.normalize(r) for r in raws]
    for row in rows:
        row["id"] = f"{row['account']}/{row['thread_id']}"
    return prio.build(rows, judged or {}, NOW, TODAY)


class ProfileCase(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = folder.name
        self.write("profile.json", TEST_PROFILE)
        patch = mock.patch.dict(os.environ, {"TRIAGE_RANK_PROFILE": os.path.join(self.folder, "profile.json")})
        patch.start()
        self.addCleanup(patch.stop)
        for name in ("PECUNIA_CASES_URL", *AUTH):
            os.environ.pop(name, None)

    def write(self, name, data):
        with open(os.path.join(self.folder, name), "w") as handle:
            json.dump(data, handle)


class Collector(ProfileCase):
    def setUp(self):
        super().setUp()
        self.seen, self.reply = [], (200, {}, b'{"items": []}')
        case = self

        class Handler(BaseHTTPRequestHandler):
            def answer(self):
                case.seen.append((self.command, self.path, dict(self.headers.items())))
                status, extra, body = case.reply
                self.send_response(status)
                for key, value in extra.items():
                    self.send_header(key, value)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            do_GET = do_POST = answer

            def log_message(self, *args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.url = f"http://127.0.0.1:{server.server_port}/app/triage/cases"

    def collect(self, **env):
        out = os.path.join(self.folder, "pecunia.json")
        with mock.patch.dict(os.environ, env), mock.patch.object(sys, "argv", ["pecunia.py", out]), \
                contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            pecunia.main()
        with open(out) as handle:
            return json.load(handle)

    def assert_auth(self, sent):
        sent = {k.lower(): v for k, v in sent.items()}
        self.assertEqual(sent["authorization"], "Bearer dummy")
        self.assertEqual(sent["cf-access-client-id"], "demo-id")
        self.assertEqual(sent["cf-access-client-secret"], "demo-pass")
        self.assertEqual(sent["user-agent"], "triage-rank/1")
        self.assertEqual(sent["accept"], "application/json")

    def test_unconfigured_runs_write_a_clean_empty_file(self):
        empty = {"account": "pecunia", "error": None, "items": []}
        self.assertEqual(self.collect(), empty)
        self.assertEqual(self.collect(PECUNIA_CASES_URL=self.url), empty)
        self.assertEqual(self.collect(PECUNIA_TRIAGE_TOKEN="dummy"), empty)
        self.assertEqual(self.seen, [])

    def test_reads_the_url_from_the_profile(self):
        self.write("profile.json", dict(TEST_PROFILE, pecunia_url=f" {self.url} "))
        self.assertIsNone(self.collect(**AUTH)["error"])
        self.assertEqual(self.seen[0][:2], ("GET", "/app/triage/cases"))

    def test_normalizes_cases_and_sends_the_headers(self):
        rows = [raw(), raw("c2", urgency="soon", due=None), raw("c3", urgency="fyi", due=None, account=None, tag=None, url=None),
                raw("c4", urgency="later"), raw(""), raw("c5", title=None), "junk"]
        self.reply = (200, {}, json.dumps({"items": rows}).encode())
        result = self.collect(PECUNIA_CASES_URL=self.url, **AUTH)
        self.assertIsNone(result["error"])
        self.assertEqual([(i["thread_id"], i["urgency"]) for i in result["items"]],
                         [("c1", "now"), ("c2", "soon"), ("c3", "fyi"), ("c4", "soon")])
        self.assertEqual(result["items"][0], {
            "source": "case", "account": "pecunia", "thread_id": "c1", "subject": "Pay the Acme Tax bill", "from": "Acme Tax",
            "last_message_at": "2026-12-01T09:00:00Z", "text": "The bill is open.",
            "full": [{"f": "Acme Tax", "t": "2026-12-01T09:00:00Z", "x": "The bill is open."}],
            "url": "https://finance.example.com/cases/c1", "due": "2026-12-20", "tag": "Finance", "urgency": "now",
            "why": "money or deadline", "noise": 0.0})
        third = result["items"][2]
        self.assertEqual((third["from"], third["tag"], third["url"], third["due"], third["why"]),
                         ("Pecunia", "Finance", None, None, "finance alert"))
        self.assert_auth(self.seen[0][2])

    def test_access_headers_need_both_values(self):
        self.collect(PECUNIA_CASES_URL=self.url, PECUNIA_TRIAGE_TOKEN="dummy", PECUNIA_ACCESS_CLIENT_ID="demo-id")
        self.assertNotIn("cf-access-client-id", {k.lower() for k in self.seen[0][2]})

    def test_failures_become_an_error(self):
        for reply in ((503, {}, b""), (200, {}, b"<html>"), (200, {}, b"[]"), (200, {}, b'{"items": {}}')):
            with self.subTest(reply=reply):
                self.reply = reply
                result = self.collect(PECUNIA_CASES_URL=self.url, **AUTH)
                self.assertTrue(result["error"])
                self.assertEqual(result["items"], [])

    def test_network_failure_becomes_an_error(self):
        with mock.patch.object(pecunia.OPENER, "open", side_effect=TimeoutError("timed out")):
            result = self.collect(PECUNIA_CASES_URL=self.url, **AUTH)
        self.assertEqual(result, {"account": "pecunia", "error": "timed out", "items": []})

    def test_a_login_redirect_is_an_error_and_never_followed(self):
        self.reply = (302, {"Location": "/login"}, b"")
        self.assertIn("302", self.collect(PECUNIA_CASES_URL=self.url, **AUTH)["error"])
        self.assertEqual(len(self.seen), 1)

    def test_dismiss_posts_to_the_encoded_case(self):
        with mock.patch.dict(os.environ, AUTH):
            self.assertEqual(pecunia.dismiss("tax/1 a", url=self.url + "/"), 200)
        method, path, sent = self.seen[0]
        self.assertEqual((method, path), ("POST", "/app/triage/cases/tax%2F1%20a/dismiss"))
        self.assert_auth(sent)


class Ranking(ProfileCase):
    def test_tiers_score_without_a_judgement(self):
        rows = {r["thread_id"]: r for r in ranked(raw("now"), raw("soon", urgency="soon"), raw("fyi", urgency="fyi", due="2026-11-01"))}
        self.assertEqual({k: (r["score"], r["u"], r["i"]) for k, r in rows.items()},
                         {"now": (92.0, 4, 4), "soon": (65.0, 3, 3), "fyi": (25.0, 1, 2)})
        row = rows["now"]
        self.assertEqual((row["due"], row["url"], row["tag"], row["why"], row["turn"], row["resolved"], row["noise"]),
                         ("2026-12-20", "https://finance.example.com/cases/c1", "Finance", "money or deadline", "me", False, 0.0))

    def test_a_judgement_cannot_change_a_case(self):
        judged = {"pecunia/c1": {"u": 0, "i": 0, "mine": 0, "act": 0, "resolved": 1, "tag": "Other"}}
        self.assertEqual(ranked(raw(), judged=judged), ranked(raw()))

    def test_a_closer_deadline_never_lowers_the_score(self):
        for urgency, expected in (("now", [92.0, 100.0, 100.0, 100.0]), ("soon", [65.0, 75.0, 80.0, 90.0])):
            scores = [ranked(raw(urgency=urgency, due=due))[0]["score"] for due in ("2026-12-20", "2026-12-08", "2026-12-03", "2026-12-01")]
            self.assertEqual(scores, expected)

    def test_a_case_from_the_owners_own_account_stays_open(self):
        row = pecunia.normalize(raw(account="Alex"))
        row.update(id="pecunia/c1", turn="them")
        self.assertEqual(prio.build([row], {}, NOW, TODAY)[0]["turn"], "me")

    def test_active_cases_get_a_summary(self):
        chosen = summarize.select(ranked(raw("now"), raw("soon", urgency="soon")))
        self.assertEqual([t["thread_id"] for t in chosen], ["now", "soon"])


class Pipeline(ProfileCase):
    def setUp(self):
        super().setUp()
        self.write("ranked.json", {"items": []})
        self.write("pecunia.json", {"account": "pecunia", "error": None, "items": [pecunia.normalize(raw())]})

    def test_cases_never_reach_jev(self):
        self.assertEqual([x["id"] for x in prio.items(self.folder)], ["pecunia/c1"])
        with mock.patch.object(prio_jev.superhuman, "Client", side_effect=prio_jev.superhuman.SuperhumanError("off")), \
                mock.patch.object(prio_jev, "sync_deadlines"), mock.patch.object(prio_jev, "cache_save"), \
                mock.patch.object(prio_jev.prio, "load", side_effect=lambda path, default: self.load(path, default)), \
                mock.patch.object(prio_jev.jev, "decide_all") as decide, mock.patch.object(prio_jev.jev, "report"), \
                mock.patch.object(sys, "argv", ["prio_jev.py", self.folder]), contextlib.redirect_stderr(io.StringIO()):
            prio_jev.main()
        decide.assert_not_called()

    def load(self, path, default):
        return ingest_triage_web.load(path, default) if path.startswith(self.folder) else default

    def test_payload_carries_the_case(self):
        self.write("priorities.json", {"items": ranked(raw())})
        data = ingest_triage_web.payload(self.folder)
        topic = data["topics"][0]
        self.assertEqual((topic["source"], topic["tag"], topic["due"], topic["url"], topic["last_message_at"]),
                         ("case", "Finance", "2026-12-20", "https://finance.example.com/cases/c1", "2026-12-01T09:00:00Z"))
        self.assertIn({"account": "pecunia", "source": "case", "state": "ok"}, data["sources"])

    def test_source_is_listed_only_with_cases_or_an_error(self):
        def listed():
            return [s for s in ingest_triage_web.sources(self.folder) if s["source"] == "case"]
        self.write("pecunia.json", {"account": "pecunia", "error": None, "items": []})
        self.assertEqual(listed(), [])
        self.write("pecunia.json", {"account": "pecunia", "error": "HTTP Error 503", "items": []})
        self.assertEqual(listed(), [{"account": "pecunia", "source": "case", "state": "failed", "reason": "HTTP Error 503"}])


if __name__ == "__main__":
    unittest.main()
