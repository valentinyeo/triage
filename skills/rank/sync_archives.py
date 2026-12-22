import argparse
import fcntl
import json
import os
import sys
import urllib.error
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import ingest_triage_web
import superhuman

API = ingest_triage_web.API
LOCK = os.path.expanduser("~/.local/state/inbox-rank/archive-sync.lock")
QUEUED = "/api/brief/marks/queued"
SYNC = "/api/brief/marks/sync"


class SyncError(RuntimeError):
    pass


def api(method, path, body=None):
    data = None if body is None else json.dumps(body).encode()
    request = urllib.request.Request(API + path, data=data, method=method, headers={
        "Authorization": f"Bearer {ingest_triage_web.token()}", "Content-Type": "application/json",
        "User-Agent": "triage-archive-sync/1"})
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            raw = response.read().decode()
    except urllib.error.HTTPError as error:
        raise SyncError(f"{method} {path} HTTP {error.code}") from None
    except (urllib.error.URLError, TimeoutError) as error:
        raise SyncError(f"{method} {path} unreachable: {error}") from None
    if not raw.strip():
        return {}
    try:
        return json.loads(raw)
    except ValueError:
        raise SyncError(f"{method} {path} gave no JSON") from None


def queued():
    data = api("GET", QUEUED)
    marks = data.get("marks") if isinstance(data, dict) else data
    return [m for m in marks or [] if isinstance(m, dict) and m.get("itemId")]


def target(mark):
    source, _, rest = str(mark["itemId"]).partition(":")
    account, _, thread_id = rest.partition(":")
    account = account or mark.get("account") or ""
    if source != "mail" or not account or not thread_id:
        return None
    return account, thread_id


def report(item_id, state, error=None, expected_updated_at=None):
    body = {"itemId": item_id, "syncState": state, "syncError": error}
    if expected_updated_at:
        body["expectedUpdatedAt"] = expected_updated_at
    try:
        api("POST", SYNC, body)
    except (SyncError, ingest_triage_web.IngestError) as failure:
        print(f"{item_id}: could not report {state}: {failure}", file=sys.stderr)
        return False
    return True


def sync(marks, dry_run=False):
    client, ok = None, True
    for mark in marks:
        item_id = mark["itemId"]
        expected_updated_at = mark.get("updatedAt")
        where = target(mark)
        if dry_run:
            print(f"would archive {where[1]} in {where[0]}" if where else f"would fail {item_id}: not a mail item")
            continue
        if where is None:
            ok = report(item_id, "failed", "not a mail item", expected_updated_at) and ok
            continue
        if client is None:
            client = superhuman.Client()
        try:
            result = client.archive(*where)
        except superhuman.SuperhumanError as error:
            print(f"{item_id}: archive failed: {error}", file=sys.stderr)
            ok = report(item_id, "failed", str(error)[:200], expected_updated_at) and ok
            continue
        print(f"{item_id}: {'already archived' if result['already_archived'] else 'archived'}")
        ok = report(item_id, "synced", expected_updated_at=expected_updated_at) and ok
    return 0 if ok else 1


def main(argv=None):
    parser = argparse.ArgumentParser(description="Archive queued Triage Web mail marks in Superhuman")
    parser.add_argument("--dry-run", action="store_true", help="print what would be archived and change nothing")
    args = parser.parse_args(argv)
    os.makedirs(os.path.dirname(LOCK), exist_ok=True)
    with open(LOCK, "w") as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            print("another archive sync is running")
            return 0
        try:
            marks = queued()
            if not marks:
                return 0
            return sync(marks, args.dry_run)
        except (SyncError, ingest_triage_web.IngestError, superhuman.SuperhumanError, OSError) as error:
            print(f"archive sync stopped: {error}", file=sys.stderr)
            return 1


if __name__ == "__main__":
    sys.exit(main())
