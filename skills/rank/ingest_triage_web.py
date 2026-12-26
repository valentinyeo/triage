import argparse
import datetime
import json
import math
import os
import re
import sys
import urllib.error
import urllib.request

import identities
import profile

API = (os.environ.get("TRIAGE_WEB_API_URL") or profile.triage_web_api_url() or "https://triage-web.example.com").rstrip("/")
TOKEN_FILE = os.path.expanduser("~/.config/triage-web/ingest-token")
HERE = os.path.dirname(os.path.abspath(__file__))
SOURCES = {"calendar", "case", "fireflies", "hypertask", "mail", "slack", "todo", "whatsapp"}
BANDS = {"likely", "sure", "unsure"}
TURNS = {"me", "seen", "them"}
CATEGORIES = {"meeting", "money", "newsletter_promo", "notification", "person_waiting", "product_alert", "receipt", "security"}
CATEGORY_ALIASES = {"client_update": "person_waiting"}
DEFAULT_CATEGORY = "notification"
COST = re.compile(r"\$([0-9]+\.[0-9]+)")
SUMMARY_TEXT = ("due", "new", "next_action", "what", "who_waits", "why_now")


class IngestError(RuntimeError):
    pass


def load(path, default=None):
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return default


def text(value):
    return "" if value is None else str(value)


def maybe_text(value):
    return None if value is None else str(value)


def number(value, default=0.0):
    try:
        out = float(value)
    except (TypeError, ValueError):
        return default
    return out if math.isfinite(out) else default


def whole(value, default=0):
    out = number(value, None)
    return default if out is None else int(round(out))


def flag(value):
    return value if isinstance(value, bool) else None


def category(value):
    value = CATEGORY_ALIASES.get(value, value)
    return value if value in CATEGORIES else DEFAULT_CATEGORY


def band(value):
    return value if value in BANDS else "unsure"


def messages(value):
    if not isinstance(value, list):
        return None
    return [{"f": text(m.get("f")), "t": text(m.get("t")), "x": text(m.get("x"))} for m in value if isinstance(m, dict)]


def thread_bodies(folder):
    bodies = {}
    for name in ("slack", "whatsapp", "hypertask"):
        data = load(os.path.join(folder, f"collected-{name}.json"), {}) or {}
        for row in data.get("items") or []:
            if not isinstance(row, dict) or not row.get("thread_id"):
                continue
            key = f"{text(row.get('account'))}/{text(row['thread_id'])}"
            entry = {}
            if row.get("text"):
                entry["text"] = text(row.get("text"))
            full = messages(row.get("full"))
            if full:
                entry["full"] = full
            if entry:
                bodies[key] = entry
    texts = load(os.path.join(folder, "prio-texts.json"), {}) or {}
    if isinstance(texts, dict):
        for key, value in texts.items():
            if isinstance(value, str) and value.strip():
                bodies.setdefault(key, {}).setdefault("text", value)
    fulls = load(os.path.join(folder, "prio-full.json"), {}) or {}
    if isinstance(fulls, dict):
        for key, value in fulls.items():
            full = messages(value)
            if full:
                bodies.setdefault(key, {})["full"] = full
    return bodies


def item(row, bodies=None):
    out = {
        "account": text(row.get("account")),
        "from": text(row.get("from")),
        "judgement": {
            "band": band(row.get("band")),
            "category": category(row.get("category")),
            "confidence": number(row.get("confidence")),
            "needs_reply": number(row.get("needs_reply")),
            "noise": number(row.get("noise")),
            "score": number(row.get("score")),
            "why": text(row.get("why")),
        },
        "last_message_at": text(row.get("last_message_at")),
        "source": row["source"],
        "subject": text(row.get("subject")),
        "thread_id": text(row["thread_id"]),
        "unread": flag(row.get("unread")),
        "url": text(row.get("url")),
    }
    extra = (bodies or {}).get(f"{out['account']}/{out['thread_id']}") or {}
    if extra.get("text"):
        out["text"] = extra["text"]
    if extra.get("full"):
        out["full"] = extra["full"]
    return out


def member(row):
    return {
        "account": text(row.get("account")),
        "act": number(row.get("act")),
        "due": maybe_text(row.get("due")),
        "from": text(row.get("from")),
        "full": messages(row.get("full")),
        "i": whole(row.get("i")),
        "know": number(row.get("know")),
        "last_message_at": text(row.get("last_message_at")),
        "new": bool(row.get("new")),
        "score": number(row.get("score")),
        "source": row["source"],
        "subject": text(row.get("subject")),
        "text": maybe_text(row.get("text")),
        "thread_id": text(row["thread_id"]),
        "turn": row.get("turn") if row.get("turn") in TURNS else "me",
        "u": whole(row.get("u")),
        "url": text(row.get("url")),
    }


def summary(value):
    if not isinstance(value, dict):
        return None
    people = [{"item": whole(p.get("item")), "name": text(p.get("name")), "said": text(p.get("said"))}
              for p in value.get("people") or [] if isinstance(p, dict) and p.get("name") and p.get("said")]
    sources = [whole(s) for s in value.get("sources") or [] if number(s, None) is not None]
    out = {k: text(value.get(k)) for k in SUMMARY_TEXT}
    out.update({"people": people, "sources": sources})
    return out


def topic(row):
    out = {
        "account": text(row.get("account")),
        "from": text(row.get("from")),
        "last_message_at": text(row.get("last_message_at")),
        "noise": number(row.get("noise"), None),
        "score": number(row.get("score")),
        "source": row["source"],
        "subject": text(row.get("subject")),
        "tag": text(row.get("tag")) or "Other",
        "thread_id": text(row["thread_id"]),
        "unread": flag(row.get("unread")),
        "url": text(row.get("url")),
    }
    for key in ("act", "confidence", "know", "mine", "needs_reply"):
        if number(row.get(key), None) is not None:
            out[key] = number(row[key])
    for key in ("i", "u"):
        if number(row.get(key), None) is not None:
            out[key] = whole(row[key])
    for key in ("case", "due_why"):
        if row.get(key) is not None:
            out[key] = text(row[key])
    if "due" in row:
        out["due"] = maybe_text(row["due"])
    if "why" in row:
        out["why"] = maybe_text(row["why"])
    if row.get("band") in BANDS:
        out["band"] = row["band"]
    if row.get("category") is not None:
        out["category"] = category(row["category"])
    if "turn" in row:
        out["turn"] = row["turn"] if row["turn"] in TURNS else None
    if "members" in row:
        rows = row["members"] if isinstance(row["members"], list) else None
        out["members"] = None if rows is None else [member(m) for m in rows if usable(m)]
    if "summary" in row:
        out["summary"] = summary(row["summary"])
    return out


def todo(row):
    out = {
        "account": text(row.get("account")),
        "from": text(row.get("from")),
        "full": messages(row.get("full")) or [],
        "last_message_at": text(row.get("last_message_at")),
        "source": row["source"],
        "subject": text(row.get("subject")),
        "text": maybe_text(row.get("text")),
        "thread_id": text(row["thread_id"]),
        "url": text(row.get("url")),
    }
    if number(row.get("deliverable"), None) is not None:
        out["deliverable"] = number(row["deliverable"])
    return out


def usable(row):
    return isinstance(row, dict) and row.get("source") in SOURCES and bool(row.get("thread_id"))


def actions(labels, resolved=(), run_at=""):
    out = [{"account": text(x.get("account")), "at": text(x.get("at")), "kind": "label", "label": text(x.get("label")),
            "thread_id": text(x.get("thread_id"))} for x in labels.get("labels") or [] if isinstance(x, dict)]
    out += [{"account": text(x.get("account")), "at": text(x.get("at")), "kind": "archive", "thread_id": text(x.get("thread_id"))}
            for x in labels.get("archive") or [] if isinstance(x, dict)]
    seen = {(a["account"], a["thread_id"], a["kind"]) for a in out}
    for row in resolved:
        account, thread_id = text(row.get("account")), text(row.get("thread_id"))
        key = (account, thread_id, "archive")
        if key in seen:
            continue
        seen.add(key)
        out.append({"account": account, "at": run_at, "kind": "archive", "thread_id": thread_id})
    return out


def file_stem(account):
    return "".join(c if c.isalnum() else "-" for c in account.lower()) + "-"


def health_files(folder):
    files = [(f"collected-{n}.json", n) for n in ("slack", "whatsapp", "hypertask")]
    files += [(f"{n}.json", n) for n in ("slack", "whatsapp", "hypertask")]
    files += [(f"{file_stem(a)}.json", "mail") for a in identities.accounts()]
    files += [(name, "calendar") for name in sorted(os.listdir(folder)) if name.startswith("calendar-") and name.endswith(".json")]
    files += [("fireflies.json", "fireflies"), ("todos.json", "todo")]
    pecunia = load(os.path.join(folder, "pecunia.json"), {}) or {}
    if pecunia.get("items") or pecunia.get("error"):
        files.append(("pecunia.json", "case"))
    return files


def sources(folder):
    chosen = {}
    for name, source in health_files(folder):
        path = os.path.join(folder, name)
        data = load(path)
        if not isinstance(data, dict):
            account = name[:-5].rstrip("-") if source in ("mail", "calendar") else source
            data = {"account": account, "error": "no output" if not os.path.exists(path) else "unreadable output"}
        account = text(data.get("account")) or source
        error = data.get("error")
        entry = {"account": account, "source": source, "state": "failed" if error else "ok"}
        if error:
            entry["reason"] = text(error)[:300]
        known = chosen.get((source, account))
        if known is None or (known["state"] == "ok" and entry["state"] == "failed"):
            chosen[(source, account)] = entry
    return list(chosen.values())


def cost(folder):
    try:
        with open(os.path.join(folder, "jev-cost.log")) as handle:
            log = handle.read()
    except OSError:
        return 0.0
    return round(sum(float(m) for m in COST.findall(log)), 5)


def payload(folder):
    ranked = load(os.path.join(folder, "ranked.json"))
    if not isinstance(ranked, dict):
        raise IngestError(f"no ranked.json in {folder}")
    priorities = load(os.path.join(folder, "priorities.json"), {}) or {}
    todos = load(os.path.join(folder, "todos.json"), {}) or {}
    labels = load(os.path.join(folder, "labels.json"), {}) or {}
    bodies = thread_bodies(folder)
    topics = [r for r in priorities.get("items") or [] if usable(r)]
    archived = [r for r in priorities.get("archived") or [] if usable(r)]
    run_at = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    badges = profile.tag_badges()
    acct_tags = profile.account_tags()
    out = {
        "actions": actions(labels, [r for r in topics if r.get("resolved") is True] + archived, run_at),
        "items": [item(r, bodies) for r in ranked.get("items") or [] if usable(r)],
        "run": {"cost_usd": cost(folder), "id": os.path.basename(os.path.normpath(folder)), "state": "ok"},
        "sources": sources(folder),
        "todos": [todo(r) for r in todos.get("items") or [] if usable(r)],
        "topics": [topic(r) for r in topics],
    }
    if badges:
        out["tag_badges"] = badges
    if acct_tags:
        out["account_tags"] = acct_tags
    return out


def token():
    value = os.environ.get("TRIAGE_WEB_INGEST_TOKEN", "").strip()
    if not value:
        try:
            with open(TOKEN_FILE) as handle:
                value = handle.read().strip()
        except OSError:
            value = ""
    if not value:
        raise IngestError(f"no ingest token: set TRIAGE_WEB_INGEST_TOKEN or write {TOKEN_FILE}")
    return value


def post(body):
    request = urllib.request.Request(API + "/api/ingest", data=body, method="POST", headers={
        "Authorization": f"Bearer {token()}", "Content-Type": "application/json", "User-Agent": "triage-rank/1"})
    try:
        with urllib.request.urlopen(request, timeout=120) as response:
            status, raw = response.status, response.read().decode()
    except urllib.error.HTTPError as error:
        raise IngestError(f"ingest HTTP {error.code}: {error.read().decode(errors='replace')[:300]}") from None
    except (urllib.error.URLError, TimeoutError) as error:
        raise IngestError(f"ingest unreachable: {error}") from None
    if status != 200:
        raise IngestError(f"ingest HTTP {status}: {raw[:300]}")
    try:
        return json.loads(raw)
    except ValueError:
        raise IngestError(f"ingest gave no JSON: {raw[:300]}") from None


def main():
    parser = argparse.ArgumentParser(description="Send one Jev run folder to Triage Web")
    parser.add_argument("folder")
    parser.add_argument("--dry-run", action="store_true", help="write payload.json into the folder and skip the POST")
    args = parser.parse_args()
    try:
        data = payload(args.folder)
        body = json.dumps(data, ensure_ascii=False, allow_nan=False).encode()
        failed = [f"{s['source']}/{s['account']}" for s in data["sources"] if s["state"] == "failed"]
        if failed:
            print("sources failed: " + ", ".join(failed), file=sys.stderr)
        if args.dry_run:
            with open(os.path.join(args.folder, "payload.json"), "wb") as handle:
                handle.write(body)
            print(f"dry run items={len(data['items'])} topics={len(data['topics'])} todos={len(data['todos'])} cost=${data['run']['cost_usd']:.5f}")
            return
        result = post(body)
    except IngestError as error:
        sys.exit(str(error))
    print(f"ingested seq={result.get('seq')} items={result.get('itemCount')} topics={len(data['topics'])} cost=${data['run']['cost_usd']:.5f}")


if __name__ == "__main__":
    main()
