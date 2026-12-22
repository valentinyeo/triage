import datetime
import hashlib
import html
import json
import re
import os
import subprocess
import sys

import jev
import profile

DAYS = 14
QUERIES = ["Next steps"]
REPO = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))
CHANNELS = profile.channels_path(REPO)
OWN_CACHE = os.path.expanduser("~/.local/state/inbox-rank/own-messages")
DELIVERABLE = 0.75
OWN_DAYS = 7
TITLE = re.compile(r"Key points:\s*(.+?)(?:\n|$)")


def questions():
    owner = profile.owner_name()
    return {"deliverable": {"type": "noul", "instructions": f"Does {owner} say in this message that they will do, deliver or still have to do a specific piece of work (for example 'will provide a report today', 'i add the data to the report', 'need to connect X to our system', 'fixing the script myself')? Asking someone to help still counts when the work is theirs. No for questions to others, thanks, opinions, shared links, or work already finished."}}


def me_line_regex():
    names = sorted({profile.owner_name(), profile.owner_full_name()} | profile.my_names(), key=len, reverse=True)
    parts = [re.escape(n) for n in names if n]
    pattern = "|".join(parts) if parts else "Owner"
    return re.compile(rf"^\s*[•\-*]\s*\*?(?:{pattern})\*?\s*[:–-]\s*(.+?)\s*$", re.I | re.M)


def search(query, count=30, project=None):
    projects = (project,) if project else profile.mine_projects()
    if not projects:
        return []
    channels = profile.channels_path(REPO)
    out = []
    for proj in projects:
        done = subprocess.run(["triage-cli", "slack", "search", "--channels", channels, "--count", str(count), "--json", proj, query], capture_output=True, text=True, timeout=120)
        if done.returncode != 0:
            raise RuntimeError((done.stderr or "slack search failed").strip()[:200])
        for block in json.loads(done.stdout or "[]") or []:
            out += block.get("matches") or []
    return out


def clean(text):
    return html.unescape(re.sub(r"<!(?:here|channel)>|:[a-z0-9_+-]+:", "", str(text or ""))).replace("*", "").strip()


def todos(matches, now):
    since = now - datetime.timedelta(days=DAYS)
    me_line = me_line_regex()
    items, seen = [], set()
    for m in matches:
        try:
            at = datetime.datetime.fromtimestamp(float(m.get("ts")), datetime.timezone.utc)
        except (TypeError, ValueError):
            continue
        if at < since or m.get("permalink") in seen:
            continue
        seen.add(m.get("permalink"))
        text = clean(m.get("text"))
        title = (TITLE.search(text).group(1).strip() if TITLE.search(text) else "#" + ((m.get("channel") or {}).get("name") or "slack"))
        for task in me_line.findall(text):
            items.append({
                "thread_id": "todo-" + hashlib.sha1(f"{m.get('permalink')}|{task}".encode()).hexdigest()[:12],
                "source": "todo",
                "account": "todo",
                "subject": task[0].upper() + task[1:],
                "from": title,
                "last_message_at": at.strftime("%Y-%m-%dT%H:%M:%SZ"),
                "url": m.get("permalink"),
                "text": f"Your next step from {title}, posted by {m.get('username') or 'someone'}: {task}",
                "full": [{"f": m.get("username") or "", "t": at.strftime("%Y-%m-%dT%H:%M:%SZ"), "x": text[:1500]}],
            })
    return items


def own_day(day, today):
    path = os.path.join(OWN_CACHE, f"{day}.json")
    if day < today and os.path.exists(path):
        with open(path) as handle:
            return json.load(handle)
    hits = search(f"from:me on:{day}", 100)
    if day < today:
        os.makedirs(OWN_CACHE, exist_ok=True)
        with open(path, "w") as handle:
            json.dump(hits, handle, ensure_ascii=False)
    return hits


def own_todos(now):
    today = now.date()
    msgs = []
    for n in range(OWN_DAYS):
        msgs += own_day((today - datetime.timedelta(days=n)).isoformat(), today.isoformat())
    msgs = [m for m in msgs if len(clean(re.sub(r"<[^>]+>", "", m.get("text") or ""))) >= 15]
    ctx = profile.context() + " This is one Slack message written by the owner."
    states = [{"context": ctx, "channel": (m.get("channel") or {}).get("name"),
               "message": clean(m.get("text"))[:800]} for m in msgs]
    answers = jev.decide_all(states, questions())
    items, seen = [], set()
    for m, a in zip(msgs, answers):
        if "error" in a or a["deliverable"]["p"] < DELIVERABLE or m.get("permalink") in seen:
            continue
        seen.add(m.get("permalink"))
        at = datetime.datetime.fromtimestamp(float(m["ts"]), datetime.timezone.utc)
        text = " ".join(clean(re.sub(r"<(?:https?://[^|>]+\|)?([^>]*)>", r"\1", m.get("text") or "")).split())
        where = "#" + ((m.get("channel") or {}).get("name") or "slack")
        items.append({
            "thread_id": "todo-" + hashlib.sha1(str(m.get("permalink")).encode()).hexdigest()[:12],
            "source": "todo", "account": "todo",
            "subject": text[:140], "from": "You in " + where,
            "last_message_at": at.strftime("%Y-%m-%dT%H:%M:%SZ"), "url": m.get("permalink"),
            "text": f"Your own promise in {where}: {text[:600]}",
            "full": [{"f": "You", "t": at.strftime("%Y-%m-%dT%H:%M:%SZ"), "x": text[:1500]}],
            "deliverable": a["deliverable"]["p"],
        })
    return items


def main():
    out = sys.argv[1]
    try:
        matches = [m for q in QUERIES for m in search(q, 50)]
        now = datetime.datetime.now(datetime.timezone.utc)
        result = {"account": "todo", "error": None, "items": todos(matches, now) + own_todos(now)}
    except Exception as error:
        result = {"account": "todo", "error": str(error)[:200], "items": []}
    with open(out, "w") as handle:
        json.dump(result, handle, ensure_ascii=False, indent=1)
    print(f"todos {len(result['items'])}" + (f" error {result['error']}" if result["error"] else ""))


if __name__ == "__main__":
    main()
