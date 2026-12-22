import json
import os
import re
import sys
import time
import urllib.request

import profile

API = "https://api.fireflies.ai/graphql"
DAYS = 14
STAMP = re.compile(r"\((\d{1,2}):(\d{2})(?::(\d{2}))?\)\s*$")


def query(key, text, variables=None):
    request = urllib.request.Request(API, data=json.dumps({"query": text, "variables": variables or {}}).encode(), headers={
        "Content-Type": "application/json", "Authorization": "Bearer " + key, "User-Agent": "triage-rank/0.1"})
    with urllib.request.urlopen(request, timeout=90) as response:
        data = json.load(response)
    if data.get("errors"):
        raise RuntimeError(data["errors"][0].get("message", "fireflies error"))
    return data["data"]


def seconds(match):
    a, b, c = match.group(1), match.group(2), match.group(3)
    return int(a) * 3600 + int(b) * 60 + int(c) if c else int(a) * 60 + int(b)


def own_tasks(action_items, owner_pattern=None):
    pat = owner_pattern or profile.owner_regex()
    tasks, owner = [], None
    for line in (action_items or "").splitlines():
        line = line.strip()
        if not line:
            continue
        head = re.fullmatch(r"\*\*(.+?)\*\*:?", line)
        if head:
            owner = head.group(1)
            continue
        if owner and pat.search(owner):
            text = line.lstrip("-•* ").strip()
            stamp = STAMP.search(text)
            tasks.append((STAMP.sub("", text).strip(), seconds(stamp) if stamp else None))
    return tasks


def context(sentences, at, before=40, after=20, limit=600, sep=" "):
    if at is None or not sentences:
        return ""
    near = [s for s in sentences if s.get("start_time") is not None and at - before <= s["start_time"] <= at + after]
    lines, last = [], None
    for s in near:
        who = s.get("speaker_name") or "?"
        if who == last:
            lines[-1] += " " + (s.get("text") or "")
        else:
            lines.append(f"{who}: {s.get('text') or ''}")
        last = who
    text = sep.join(lines)
    return text[-limit:]


def collect(key, now_ms):
    since = now_ms - DAYS * 864e5
    meetings = query(key, "query($n:Int){ transcripts(limit:$n){ id title date } }", {"n": 50})["transcripts"]
    items = []
    for meeting in meetings:
        if (meeting.get("date") or 0) < since:
            continue
        full = query(key, "query($id:String!){ transcript(id:$id){ id title date participants transcript_url summary { action_items } sentences { speaker_name text start_time } } }", {"id": meeting["id"]})["transcript"]
        when = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(full["date"] / 1000))
        base = full.get("transcript_url") or f"https://app.fireflies.ai/view/{full['id']}"
        pat = profile.owner_regex()
        for n, (task, at) in enumerate(own_tasks((full.get("summary") or {}).get("action_items"), owner_pattern=pat)):
            items.append({
                "thread_id": f"ff-{full['id']}-{n}",
                "source": "fireflies",
                "account": "fireflies",
                "subject": task,
                "from": full.get("title") or "Meeting",
                "last_message_at": when,
                "participants": [p for p in full.get("participants") or [] if not pat.search(p)][:8],
                "quote": context(full.get("sentences") or [], at),
                "text": f"Your task from the meeting {full.get('title') or 'Meeting'}: {task}. What was said: " + context(full.get("sentences") or [], at, 90, 30, 900),
                "full": [{"f": full.get("title") or "Meeting", "t": when, "x": f"Your task: {task}\n\nWhat was said:\n" + context(full.get("sentences") or [], at, 90, 30, 780, "\n")}],
                "url": base + (f"?t={at}" if at is not None else ""),
            })
    return items


def main():
    out = sys.argv[1]
    key = os.environ.get("FIREFLIES_API_KEY", "")
    try:
        result = {"account": "fireflies", "error": None if key else "no key", "items": collect(key, time.time() * 1000) if key else []}
    except Exception as error:
        result = {"account": "fireflies", "error": str(error)[:200], "items": []}
    with open(out, "w") as handle:
        json.dump(result, handle, indent=1)
    print(f"fireflies {len(result['items'])} tasks" + (f" error {result['error']}" if result["error"] else ""))


if __name__ == "__main__":
    main()
