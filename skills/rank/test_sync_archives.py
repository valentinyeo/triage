import io
import os
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import superhuman
import sync_archives

ACCOUNT = "alex@example.com"


def mark(item_id, account=ACCOUNT, updated_at=None):
    row = {"itemId": item_id, "account": account, "mark": "archive", "syncState": "queued", "syncError": None}
    if updated_at is not None:
        row["updatedAt"] = updated_at
    return row


class FakeSuperhuman(superhuman.Client):
    def __init__(self, threads):
        self.threads_by_id = threads
        self.calls = []

    def call(self, name, args, tries=3):
        self.calls.append((name, dict(args)))
        if name == "get_thread":
            found = self.threads_by_id.get(args["thread_id"])
            if found is None:
                raise superhuman.SuperhumanError("get_thread: thread not found")
            return found
        if name == "update_thread":
            return {"ok": True}
        raise AssertionError(f"unexpected tool {name}")

    def updates(self):
        return [args for name, args in self.calls if name == "update_thread"]


class FakeApi:
    def __init__(self, marks):
        self.marks = marks
        self.posts = []
        self.gets = 0

    def __call__(self, method, path, body=None):
        if method == "GET" and path == "/api/brief/marks/queued":
            self.gets += 1
            return {"marks": self.marks}
        if method == "POST" and path == "/api/brief/marks/sync":
            self.posts.append(body)
            return {"ok": True}
        raise AssertionError(f"unexpected request {method} {path}")


class SyncArchives(unittest.TestCase):
    def setUp(self):
        folder = tempfile.mkdtemp()
        self.lock = os.path.join(folder, "state", "archive-sync.lock")
        patcher = mock.patch.object(sync_archives, "LOCK", self.lock)
        patcher.start()
        self.addCleanup(patcher.stop)

    def run_sync(self, marks, client=None, argv=()):
        api = FakeApi(marks)
        factory = mock.Mock(return_value=client)
        out, err = io.StringIO(), io.StringIO()
        with mock.patch.object(sync_archives, "api", api), \
                mock.patch.object(sync_archives.superhuman, "Client", factory), \
                redirect_stdout(out), redirect_stderr(err):
            code = sync_archives.main(list(argv))
        return code, api, factory, out.getvalue() + err.getvalue()

    def test_empty_queue_exits_zero_without_superhuman(self):
        code, api, factory, _ = self.run_sync([])
        self.assertEqual(code, 0)
        self.assertEqual(api.gets, 1)
        factory.assert_not_called()
        self.assertEqual(api.posts, [])

    def test_queued_mark_archives_with_last_message_and_reports_synced(self):
        client = FakeSuperhuman({"t-1": {"labels": ["INBOX", "UNREAD"], "last_message_id": "m-9"}})
        code, api, factory, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t-1")], client)
        self.assertEqual(code, 0)
        factory.assert_called_once_with()
        self.assertEqual(client.updates(), [{"acting_email": ACCOUNT, "thread_id": "t-1", "last_message_id": "m-9", "mark_done": True}])
        self.assertEqual(api.posts, [{"itemId": f"mail:{ACCOUNT}:t-1", "syncState": "synced", "syncError": None}])

    def test_last_message_id_falls_back_to_messages(self):
        client = FakeSuperhuman({"t-2": {"labels": ["INBOX"], "messages": [{"id": "m-1"}, {"message_id": "m-2"}]}})
        code, api, _, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t-2")], client)
        self.assertEqual(code, 0)
        self.assertEqual(client.updates()[0]["last_message_id"], "m-2")
        self.assertEqual(api.posts[0]["syncState"], "synced")

    def test_thread_id_keeps_its_colons(self):
        client = FakeSuperhuman({"t:with:colons": {"labels": ["INBOX"], "last_message_id": "m-3"}})
        code, api, _, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t:with:colons")], client)
        self.assertEqual(code, 0)
        self.assertEqual(client.updates()[0]["thread_id"], "t:with:colons")
        self.assertEqual(client.updates()[0]["acting_email"], ACCOUNT)

    def test_already_archived_thread_skips_update_and_reports_synced(self):
        client = FakeSuperhuman({"t-1": {"labels": ["SENT"], "last_message_id": "m-9"}})
        code, api, _, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t-1")], client)
        self.assertEqual(code, 0)
        self.assertEqual(client.updates(), [])
        self.assertEqual(api.posts, [{"itemId": f"mail:{ACCOUNT}:t-1", "syncState": "synced", "syncError": None}])

    def test_thread_error_reports_failed_and_continues(self):
        client = FakeSuperhuman({"t-ok": {"labels": ["INBOX"], "last_message_id": "m-1"}})
        marks = [mark(f"mail:{ACCOUNT}:t-gone"), mark(f"mail:{ACCOUNT}:t-ok")]
        code, api, factory, _ = self.run_sync(marks, client)
        self.assertEqual(code, 0)
        factory.assert_called_once_with()
        self.assertEqual(api.posts[0]["itemId"], f"mail:{ACCOUNT}:t-gone")
        self.assertEqual(api.posts[0]["syncState"], "failed")
        self.assertIn("thread not found", api.posts[0]["syncError"])
        self.assertLessEqual(len(api.posts[0]["syncError"]), 200)
        self.assertEqual(api.posts[1], {"itemId": f"mail:{ACCOUNT}:t-ok", "syncState": "synced", "syncError": None})
        self.assertEqual(len(client.updates()), 1)

    def test_missing_last_message_id_reports_failed(self):
        client = FakeSuperhuman({"t-1": {"labels": ["INBOX"], "messages": []}})
        code, api, _, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t-1")], client)
        self.assertEqual(code, 0)
        self.assertEqual(client.updates(), [])
        self.assertEqual(api.posts[0]["syncState"], "failed")
        self.assertIn("last_message_id", api.posts[0]["syncError"])

    def test_synced_report_forwards_expected_updated_at(self):
        client = FakeSuperhuman({"t-1": {"labels": ["INBOX"], "last_message_id": "m-1"}})
        code, api, _, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t-1", updated_at="2026-01-02T03:04:05.000Z")], client)
        self.assertEqual(code, 0)
        self.assertEqual(api.posts, [{"itemId": f"mail:{ACCOUNT}:t-1", "syncState": "synced", "syncError": None,
                                      "expectedUpdatedAt": "2026-01-02T03:04:05.000Z"}])

    def test_superhuman_failure_report_forwards_expected_updated_at(self):
        client = FakeSuperhuman({})
        code, api, _, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t-gone", updated_at="2026-01-02T03:04:05.000Z")], client)
        self.assertEqual(code, 0)
        self.assertEqual(api.posts[0]["syncState"], "failed")
        self.assertEqual(api.posts[0]["expectedUpdatedAt"], "2026-01-02T03:04:05.000Z")

    def test_malformed_item_report_forwards_expected_updated_at(self):
        code, api, factory, _ = self.run_sync([mark("garbage", updated_at="2026-01-02T03:04:05.000Z")])
        self.assertEqual(code, 0)
        factory.assert_not_called()
        self.assertEqual(api.posts[0]["syncState"], "failed")
        self.assertEqual(api.posts[0]["expectedUpdatedAt"], "2026-01-02T03:04:05.000Z")

    def test_report_omits_expected_updated_at_when_mark_has_none(self):
        client = FakeSuperhuman({"t-1": {"labels": ["INBOX"], "last_message_id": "m-1"}})
        code, api, _, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t-1"), mark("garbage")], client)
        self.assertEqual(code, 0)
        self.assertEqual(len(api.posts), 2)
        for post in api.posts:
            self.assertNotIn("expectedUpdatedAt", post)

    def test_report_omits_expected_updated_at_when_it_is_empty(self):
        client = FakeSuperhuman({"t-1": {"labels": ["INBOX"], "last_message_id": "m-1"}})
        code, api, _, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t-1", updated_at="")], client)
        self.assertEqual(code, 0)
        self.assertNotIn("expectedUpdatedAt", api.posts[0])

    def test_malformed_item_ids_report_failed_without_crashing(self):
        client = FakeSuperhuman({"t-1": {"labels": ["INBOX"], "last_message_id": "m-1"}})
        marks = [mark("slack:acme:C01GROWTH-1796219212.388479"), mark("mail:no-thread"), mark("garbage"),
                 mark(f"mail:{ACCOUNT}:t-1")]
        code, api, _, _ = self.run_sync(marks, client)
        self.assertEqual(code, 0)
        states = [(p["itemId"], p["syncState"]) for p in api.posts]
        self.assertEqual(states, [("slack:acme:C01GROWTH-1796219212.388479", "failed"), ("mail:no-thread", "failed"),
                                  ("garbage", "failed"), (f"mail:{ACCOUNT}:t-1", "synced")])
        self.assertTrue(all(p["syncError"] for p in api.posts[:3]))

    def test_only_malformed_marks_never_open_superhuman(self):
        code, api, factory, _ = self.run_sync([mark("whatsapp:wacli:123@s.whatsapp.net")])
        self.assertEqual(code, 0)
        factory.assert_not_called()
        self.assertEqual(api.posts[0]["syncState"], "failed")

    def test_superhuman_login_failure_exits_nonzero_without_reporting(self):
        api = FakeApi([mark(f"mail:{ACCOUNT}:t-1")])
        factory = mock.Mock(side_effect=superhuman.SuperhumanError("Superhuman login expired"))
        with mock.patch.object(sync_archives, "api", api), \
                mock.patch.object(sync_archives.superhuman, "Client", factory), \
                redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
            code = sync_archives.main([])
        self.assertNotEqual(code, 0)
        self.assertEqual(api.posts, [])

    def test_dry_run_never_mutates_or_reports(self):
        client = FakeSuperhuman({"t-1": {"labels": ["INBOX"], "last_message_id": "m-1"}})
        code, api, _, output = self.run_sync([mark(f"mail:{ACCOUNT}:t-1"), mark("garbage")], client, ["--dry-run"])
        self.assertEqual(code, 0)
        self.assertEqual(client.updates(), [])
        self.assertEqual(api.posts, [])
        self.assertIn("t-1", output)

    def test_held_lock_skips_the_tick(self):
        os.makedirs(os.path.dirname(self.lock), exist_ok=True)
        with open(self.lock, "w") as held:
            sync_archives.fcntl.flock(held, sync_archives.fcntl.LOCK_EX | sync_archives.fcntl.LOCK_NB)
            code, api, factory, _ = self.run_sync([mark(f"mail:{ACCOUNT}:t-1")])
        self.assertEqual(code, 0)
        self.assertEqual(api.gets, 0)
        factory.assert_not_called()


class ArchiveMethod(unittest.TestCase):
    def test_archive_is_idempotent(self):
        client = FakeSuperhuman({"t-1": {"labels": [], "last_message_id": "m-1"}})
        self.assertEqual(client.archive(ACCOUNT, "t-1"), {"archived": True, "already_archived": True})
        self.assertEqual(client.updates(), [])
        self.assertEqual(client.calls[0], ("get_thread", {"acting_email": ACCOUNT, "thread_id": "t-1",
                                                          "message_limit": 1, "include_comments": False}))

    def test_archive_marks_done_never_trashes(self):
        client = FakeSuperhuman({"t-1": {"labels": ["INBOX"], "last_message_id": "m-1"}})
        self.assertEqual(client.archive(ACCOUNT, "t-1"), {"archived": True, "already_archived": False})
        self.assertEqual([name for name, _ in client.calls], ["get_thread", "update_thread"])
        self.assertIs(client.updates()[0]["mark_done"], True)


if __name__ == "__main__":
    unittest.main()
