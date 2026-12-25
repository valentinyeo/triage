import datetime
import hashlib
import json
import os
import re
import sys
import threading
import time
from concurrent.futures import ThreadPoolExecutor

import identities
import jev
import judge_main
import meeting_invites
import meeting_notes
import prio
import profile
import superhuman

CONTEXT = profile.context()
SWEEP_DAYS = 45
SWEEP_LIMIT = 150
OPEN_CAP = 100
OWES = 0.6
AUTOMATED = re.compile(r"no-?reply|do-?not-?reply|notification|newsletter|mailer|news@|info@|updates?@|marketing|digest|alerts?@|support@github|calendar-notification|gemini-notes@google\.com", re.I)
SKIP_LABELS = {"CATEGORY_PROMOTIONS", "CATEGORY_SOCIAL", "CATEGORY_FORUMS"}
DUE = {"overdue": -1, "today": 0, "tomorrow": 1, "within 7 days": 6, "within 30 days": 25, "later": 60, "no date": None}
U_SCALE = ["nothing to do", "someday", "within a month", "this week or a named date within 7 days", "today, or a person is blocked now"]
I_SCALE = ["no value", "minor", "useful", "clearly moves one of their businesses or a client goal", "client revenue, money, legal, or a promise to a client"]
U_LABEL = ["nothing due", "someday", "this month", "this week", "today"]
I_LABEL = ["no value", "minor", "useful", "moves a business", "money or client"]
TAGS = profile.tags()


def turn_text():
    owner = profile.owner_name()
    return {
        "me": f"Nobody has answered {owner}'s side yet, or a new message came after their last reply",
        "them": f"{owner} replied last; the ball is with the others",
        "seen": f"{owner} has read this and not replied",
    }


def owes_q():
    owner = profile.owner_name()
    return {"type": "noul", "instructions": f"Does {owner} still owe a payment, reply, decision or deliverable that they promised or that someone asked for by a time, and the thread does not show it done? Promises {owner} made count."}


def due_q():
    owner = profile.owner_name()
    return {"type": "choice", "instructions": f"Compared with today, when is what {owner} owes due? 'After the turn of the month' means the 1st of the next month. A date already passed is overdue.",
            "criteria": {"overdue": "the date has passed and it is still not done", "today": "due today", "tomorrow": "due tomorrow",
                         "within 7 days": "due within the next 7 days", "within 30 days": "due within the next 30 days",
                         "later": "due more than 30 days away", "no date": "no date or time is named or implied"}}


BODY_CACHE = os.path.expanduser("~/.local/state/inbox-rank/body-cache.json")
DEADLINES_CACHE = os.environ.get("TRIAGE_DEADLINES_CACHE") or os.path.expanduser("~/.local/state/inbox-rank/deadlines-cache.json")
JUDGE_CACHE = os.environ.get("TRIAGE_JUDGE_CACHE") or os.path.expanduser("~/.local/state/inbox-rank/prio-judge-cache.json")
DEADLINES_TTL = int(os.environ.get("TRIAGE_DEADLINES_TTL", "3600"))
NOTES_LIMIT = 20000
_bodies = None
_bodies_lock = threading.Lock()


def bodies():
    global _bodies
    if _bodies is None:
        _bodies = prio.load(BODY_CACHE, {})
    return _bodies


def cache_save(path, data):
    folder = os.path.dirname(path)
    if folder:
        os.makedirs(folder, exist_ok=True)
    tmp = f"{path}.{os.getpid()}.tmp"
    with open(tmp, "w") as handle:
        json.dump(data, handle, ensure_ascii=False)
    os.replace(tmp, path)


def save_bodies(keep):
    cache_save(BODY_CACHE, {k: v for k, v in bodies().items() if k in keep})


def notes_body(client, account, thread_id, subject):
    messages = superhuman.messages(client.thread(account, thread_id, 1), NOTES_LIMIT)
    tasks = meeting_notes.valentin_tasks(" ".join(m.get("text") or "" for m in messages))
    if not tasks:
        return []
    last = messages[-1] if messages else {}
    return [{"from": last.get("from"), "sent": last.get("sent"), "text": meeting_notes.format_tasks(subject or "Meeting", tasks)}]


def thread_body(client, account, thread_id, stamp, used, subject=None, notes=False):
    k = f"{account}/{thread_id}/{stamp}" + ("/mn" if notes else "") if stamp else None
    if k:
        used.add(k)
        with _bodies_lock:
            if k in bodies():
                return bodies()[k]
    if client is None:
        return None
    try:
        b = notes_body(client, account, thread_id, subject) if notes else superhuman.messages(client.thread(account, thread_id, 4), 1500)
    except superhuman.SuperhumanError:
        return None
    if k:
        with _bodies_lock:
            bodies()[k] = b
    return b


def due_date(bucket, today):
    days = DUE.get(bucket)
    return None if days is None else (today + datetime.timedelta(days=days)).isoformat()


def sweep(account, today, client, used):
    now = datetime.datetime.now(datetime.timezone.utc)
    start = (today - datetime.timedelta(days=SWEEP_DAYS)).isoformat()
    try:
        seen, threads = set(), []
        for label in ("SENT", "INBOX"):
            for t in client.threads(account, [label], SWEEP_LIMIT, start_date=start, pages=3):
                if t["thread_id"] not in seen:
                    seen.add(t["thread_id"])
                    threads.append(t)
    except superhuman.SuperhumanError as error:
        return {"account": account, "error": str(error), "items": []}
    people = [t for t in threads if not (set(t.get("labels") or []) & SKIP_LABELS)
              and not meeting_notes.is_meeting_notes(" ".join(t.get("participants") or []), t.get("subject"))
              and not meeting_invites.is_past_invitation(t.get("subject"), now=now, message_count=t.get("message_count"))
              and not judge_main.is_phishing(t)
              and not all(AUTOMATED.search(p or "") for p in (t.get("participants") or []) if p not in prio_me())][:OPEN_CAP]

    def body(t):
        return thread_body(client, account, t["thread_id"], t.get("last_message_at"), used) or []
    with ThreadPoolExecutor(6) as pool:
        bodies = list(pool.map(body, people))
    states = [{"context": profile.context(), "today": today.isoformat(), "subject": t.get("subject"), "messages": b} for t, b in zip(people, bodies)]
    answers = jev.decide_all(states, {"owes": owes_q(), "due": due_q()})
    items = []
    for t, s, a in zip(people, states, answers):
        if "error" in a or a["owes"]["p"] < OWES or a["due"]["value"] == "no date":
            continue
        last = (s["messages"] or [{}])[-1]
        items.append({"thread_id": t["thread_id"], "subject": t.get("subject"), "from": last.get("from"),
                      "unread": "UNREAD" in (t.get("labels") or []), "archived": "INBOX" not in (t.get("labels") or []),
                      "last_message_at": t.get("last_message_at"), "due": due_date(a["due"]["value"], today),
                      "promise": a["due"]["value"], "owes": a["owes"]["p"], "text": s["messages"]})
    return {"account": account, "error": None, "items": items}


def prio_me():
    return identities.my_emails()


def deadline_stem(account):
    return "".join(c if c.isalnum() else "-" for c in account.lower()) + "-"


def write_deadline(folder, account, data):
    with open(os.path.join(folder, f"deadlines-{deadline_stem(account)}.json"), "w") as handle:
        json.dump(data, handle, ensure_ascii=False)


def fresh_deadlines(accounts, today):
    cache = prio.load(DEADLINES_CACHE, {})
    if not isinstance(cache, dict) or cache.get("today") != today.isoformat():
        return None
    swept = cache.get("swept_at")
    if not isinstance(swept, (int, float)) or time.time() - swept >= DEADLINES_TTL:
        return None
    cached = cache.get("accounts")
    if not isinstance(cached, dict):
        return None
    if not all(isinstance(cached.get(a), dict) and cached[a].get("error") is None for a in accounts):
        return None
    return cached


def sync_deadlines(folder, accounts, today, client, login, used):
    cached = fresh_deadlines(accounts, today)
    if cached is not None:
        for account in accounts:
            write_deadline(folder, account, cached[account])
        print(f"deadlines cached {len(accounts)}", file=sys.stderr)
        return
    cache = {"swept_at": time.time(), "today": today.isoformat(), "accounts": {}}
    for account in accounts:
        data = sweep(account, today, client, used) if client else {"account": account, "error": login, "items": []}
        write_deadline(folder, account, data)
        if data.get("error") is None:
            cache["accounts"][account] = data
    cache_save(DEADLINES_CACHE, cache)
    print(f"deadlines swept {len(accounts)}", file=sys.stderr)


def thread_messages(x, texts):
    found = texts.get(x.get("id"))
    if found:
        return found
    full = x.get("full")
    if isinstance(full, list) and full:
        return [{"from": m.get("f"), "sent": m.get("t"), "text": m.get("x")} for m in full]
    return None


def judge_fingerprint(x, texts, today):
    body = texts.get(x.get("id"))
    msgs = thread_messages(x, texts)
    digest = hashlib.sha256(json.dumps([body, x.get("text"), msgs], ensure_ascii=False).encode()).hexdigest()[:16]
    raw = json.dumps([today.isoformat(), x.get("source"), x.get("id"), x.get("from"), x.get("last_message_at"),
                      x.get("turn"), x.get("due"), x.get("promise"), x.get("subject"), x.get("why"), x.get("quote"),
                      "v2-resolved", digest], ensure_ascii=False)
    return hashlib.sha256(raw.encode()).hexdigest()


def questions():
    owner = profile.owner_name()
    return {
        "u": {"type": "score", "instructions": f"How urgent is this for {owner}? Judge from today's date and any due date.", "criteria": U_SCALE},
        "i": {"type": "score", "instructions": f"How important is this for {owner}'s businesses and clients?", "criteria": I_SCALE},
        "mine": {"type": "noul", "instructions": f"Must {owner} act on this directly, rather than someone else or nobody?"},
        "tag": {"type": "choice", "instructions": "Which client or topic is this about?", "criteria": profile.tags()},
        "owes": owes_q(),
        "due": due_q(),
        "own_promise": {"type": "noul", "instructions": f"Did {owner} promise in this thread to pay, send or do something by a time, and no later message in the thread shows it done?"},
        "last_promise": {"type": "noul", "instructions": f"Look only at the newest (last) message in chronological order in the thread. Is it from {owner} and does it only promise future work (for example 'I will do it today'), rather than deliver the answer, file, payment or result itself?"},
        "resolved": {"type": "noul", "instructions": f"Look at the chronological messages from oldest to newest. Is this thread already resolved, handled, or closed so {owner} has nothing left to do? Yes when {owner} already answered, decided, approved, or handed it off, or when the conversation ended with agreement, thanks, or a positive reaction (such as raised_hands, thumbsup, +1, white_check_mark, ok_hand, pray) and {owner} did not leave an unfulfilled promise of their own. No if anyone is still waiting on {owner} or if {owner} promised future work (such as 'will do today' or 'will respond in a bit') that they have not delivered yet."},
        "act": {"type": "noul", "instructions": f"Does {owner} have to do something about this: reply, decide, pay, build, send or attend? No when it is only for information."},
        "know": {"type": "noul", "instructions": f"Should {owner} know about this today even if they have nothing to do, for example a client update, a result, a risk or a change?"},
    }


def top(probs):
    return max(range(len(probs)), key=lambda n: probs[n]) if probs else 0


STATE_KEEP = ("source", "subject", "from", "why", "quote", "text", "last_message_at", "due", "promise")


def build_state(x, texts, today):
    msgs = thread_messages(x, texts)
    turns = turn_text()
    ctx = profile.context()
    base = {k: x[k] for k in STATE_KEEP if x.get(k) and not (k == "text" and msgs)}
    return dict(base, reply_state=turns[x.get("turn", "me")], context=ctx,
                today=today.isoformat(), messages=msgs)


def main():
    folder = sys.argv[1]
    today = datetime.datetime.now().astimezone().date()
    try:
        client, login = superhuman.Client(), None
    except superhuman.SuperhumanError as error:
        client, login = None, str(error)
        print(f"superhuman unavailable, mail sweep skipped: {login}", file=sys.stderr)
    used = set()
    sync_deadlines(folder, identities.accounts(), today, client, login, used)
    jev.report("deadline sweep")
    rows = [x for x in prio.items(folder) if not prio.is_case(x)]
    texts = {}
    for path in os.listdir(folder):
        if path.startswith("deadlines-") and path.endswith(".json"):
            data = prio.load(os.path.join(folder, path), {})
            for d in data.get("items", []):
                texts[f"{data.get('account')}/{d['thread_id']}"] = d.get("text")
    mail = [x for x in rows if x.get("source") == "mail" and x["id"] not in texts]

    def body(x):
        notes = meeting_notes.is_meeting_notes(x.get("from"), x.get("subject"))
        return thread_body(client, x["account"], x["thread_id"], x.get("last_message_at"), used, x.get("subject"), notes)
    with ThreadPoolExecutor(6) as pool:
        for x, b in zip(mail, pool.map(body, mail)):
            texts[x["id"]] = b
    save_bodies(used)
    cache = prio.load(JUDGE_CACHE, {})
    if not isinstance(cache, dict):
        cache = {}
    keys = [judge_fingerprint(x, texts, today) for x in rows]
    answers = [cache.get(k) for k in keys]
    todo = [n for n, a in enumerate(answers) if not isinstance(a, dict)]
    if todo:
        for n, a in zip(todo, jev.decide_all([build_state(rows[n], texts, today) for n in todo], questions())):
            answers[n] = a
    cache_save(JUDGE_CACHE, {k: a for k, a in zip(keys, answers) if "error" not in a})
    print(f"priorities {len(rows)} ({len(todo)} fresh, {len(rows) - len(todo)} cached)", file=sys.stderr)
    judged = []
    for x, a in zip(rows, answers):
        if "error" in a:
            continue
        u, i = a["u"]["probs"], a["i"]["probs"]
        owes = a["owes"]["p"]
        bucket = a["due"]["value"]
        due = x.get("due") or (due_date(bucket, today) if owes >= OWES else None)
        judged.append({"id": x["id"], "u": {"probs": u}, "i": {"probs": i}, "u_why": U_LABEL[top(u)], "i_why": I_LABEL[top(i)],
                       "mine": a["mine"]["p"], "own_promise": a["own_promise"]["p"], "last_promise": a["last_promise"]["p"], "owes": owes, "act": a["act"]["p"], "know": a["know"]["p"], "resolved": a.get("resolved", {}).get("p", 0.0), "tag": a["tag"]["value"], "due": due,
                       "due_why": "" if not due else x.get("promise") if x.get("promise") in DUE else "" if x.get("due") else bucket})
    for old in os.listdir(folder):
        if old.startswith("prio-judge-") or old.startswith("prio-batch-"):
            os.remove(os.path.join(folder, old))
    with open(os.path.join(folder, "prio-full.json"), "w") as handle:
        json.dump({k: [{"f": m.get("from") or "", "t": m.get("sent") or "", "x": (m.get("text") or "")[:1200]} for m in v[-6:]]
                   for k, v in texts.items() if v}, handle, ensure_ascii=False)
    with open(os.path.join(folder, "prio-texts.json"), "w") as handle:
        json.dump({k: " | ".join(f"{m.get('from') or ''}: {m.get('text') or ''}" for m in v)[-1500:] for k, v in texts.items() if v}, handle, ensure_ascii=False)
    with open(os.path.join(folder, "prio-judge-0.txt"), "w") as handle:
        json.dump({"items": judged}, handle, ensure_ascii=False)
    jev.report(f"priorities {len(judged)} of {len(rows)}")


if __name__ == "__main__":
    main()
