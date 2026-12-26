import glob
import hashlib
import json
import os
import re
import sys
import urllib.parse
from datetime import date, datetime, timezone

import identities
import profile

LIMIT = 250
INBOX_LIMIT = 100
INBOX_PAGES = 2
VERIFY_MESSAGES = 20
ME = identities.my_emails() | profile.my_names()
TURN_FACTOR = {"me": 1.0, "seen": 0.5, "them": 0.3}
BUCKETS = {"overdue", "today", "tomorrow", "within 7 days", "within 30 days", "later"}
MEETING_DAYS = 3
NAMED = profile.owner_regex()
VIP = profile.vip_regex()
VIP_DAYS = 3
HYPERTASK_VIP_DAYS = 14
FOCUS_CHANNELS = profile.focus_channels()
FULL_KEEP = 5
FULL_CHARS = 900
CASE_TIERS = {
    "now": {"score": 92.0, "u": 4, "i": 4, "mine": 0.95, "act": 0.95, "know": 0.9, "u_why": "today", "i_why": "finance obligation"},
    "soon": {"score": 65.0, "u": 3, "i": 3, "mine": 0.85, "act": 0.85, "know": 0.8, "u_why": "this week", "i_why": "finance obligation"},
    "fyi": {"score": 25.0, "u": 1, "i": 2, "mine": 0.3, "act": 0.2, "know": 0.8, "u_why": "someday", "i_why": "finance update"},
}


def my_identities():
    return identities.my_emails() | profile.my_names()


def combined(u, i, mine):
    return round(100 * (0.6 * u * i / 16 + 0.3 * i / 4 + 0.1 * u / 4) * (0.4 + 0.6 * mine), 1)


def deadline_score(score, due, today):
    if not due:
        return score
    days = (due - today).days
    if days < 0:
        return max(score, 90.0)
    if days <= 2:
        return max(score, 80.0)
    if days <= 7:
        return min(100.0, score + 10)
    return score


def load(path, default):
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, json.JSONDecodeError):
        return default


def parse_json(raw):
    match = re.search(r"\{.*\}", raw, re.S)
    if not match:
        return {}
    try:
        return json.loads(match.group(0))
    except json.JSONDecodeError:
        return {}


def hypertask_due(path):
    data = load(path, [])
    tasks = data if isinstance(data, list) else next((v for v in data.values() if isinstance(v, list)), []) if isinstance(data, dict) else []
    out = []
    for task in tasks:
        if not task.get("dueDate"):
            continue
        project, number = task.get("projectId"), task.get("ticketNumber")
        out.append({
            "source": "hypertask", "account": task.get("triage_account") or "hypertask", "thread_id": f"task-{task.get('id')}",
            "subject": task.get("title") or "", "from": "assigned to you", "why": "Hypertask task with a due date",
            "last_message_at": task.get("updatedAt") or task.get("createdAt"), "due": str(task["dueDate"])[:10],
            "url": f"https://app.hypertask.ai/detail/project-{project}/{number}" if project and number else "https://app.hypertask.ai/inbox",
        })
    return out


def items(folder):
    ranked = load(os.path.join(folder, "ranked.json"), {"items": []})["items"]
    rows = [x for x in ranked if x.get("source") != "calendar" and (x.get("noise") or 0) < 0.8][:LIMIT]
    texts, flags = {}, {}
    for name in ("slack", "whatsapp", "hypertask"):
        for c in load(os.path.join(folder, f"collected-{name}.json"), {}).get("items", []):
            key = f"{c.get('account')}/{c['thread_id']}"
            texts[key] = " ".join(str(c.get("text") or "").split())[:1500]
            flags[key] = {k: c[k] for k in ("reply_to_me", "last_from_me", "full", "mention", "top_level") if k in c}
            if name == "hypertask":
                flags[key]["is_bot"] = bool(c.get("is_bot"))
    mail_texts = load(os.path.join(folder, "prio-texts.json"), {})
    for x in rows:
        key = f"{x.get('account')}/{x.get('thread_id')}"
        for k, v in flags.get(key, {}).items():
            x.setdefault(k, v)
        if texts.get(key):
            x["text"] = texts[key]
        elif mail_texts.get(key):
            x["text"] = mail_texts[key]
    rows += load(os.path.join(folder, "fireflies.json"), {}).get("items", [])
    rows += load(os.path.join(folder, "todos.json"), {}).get("items", [])
    rows += load(os.path.join(folder, "pecunia.json"), {}).get("items", [])
    rows += hypertask_due(os.path.join(folder, "hypertask-due.json"))
    for path in sorted(glob.glob(os.path.join(folder, "deadlines-*.json"))):
        data = load(path, {})
        for d in data.get("items", []):
            if d.get("thread_id") and not d.get("archived"):
                rows.append({"source": "mail", "account": data.get("account"), "thread_id": d["thread_id"], "subject": d.get("subject"), "unread": d.get("unread"),
                             "from": d.get("from"), "why": d.get("promise"), "promise": d.get("promise"), "due": d.get("due"),
                             "last_message_at": d.get("last_message_at")})
    out, mail_full = {}, load(os.path.join(folder, "prio-full.json"), {})
    for x in rows:
        x["id"] = f"{x['account']}/{x['thread_id']}"
        if not x.get("full") and mail_full.get(x["id"]):
            x["full"] = mail_full[x["id"]]
        x["turn"] = turn_of(x)
        if x["id"] in out:
            for k in ("due", "promise"):
                if x.get(k) and not out[x["id"]].get(k):
                    out[x["id"]][k] = x[k]
            continue
        out[x["id"]] = x
    return replied_later(list(out.values()))


SLACK_PERMALINK = re.compile(r"/archives/([A-Z0-9]+)/p(\d{10})(\d{6})")


def is_me(name):
    name = str(name or "").strip().lower()
    return any(name == m.lower() or name.endswith("<" + m.lower() + ">") for m in my_identities())


def replied_later(rows):
    top = [x for x in rows if x.get("source") == "slack" and x.get("top_level")]
    mine = {}
    for x in top:
        k = (x.get("account"), str(x.get("thread_id")).split("-")[0])
        stamps = [m.get("t") or "" for m in x.get("full") or [] if is_me(m.get("f"))]
        if x["turn"] == "them":
            stamps.append(x.get("last_message_at") or "")
        mine[k] = max([mine.get(k, "")] + stamps)
    for x in top:
        if x["turn"] == "me" and (x.get("last_message_at") or "") < mine.get((x.get("account"), str(x.get("thread_id")).split("-")[0]), ""):
            x["turn"] = "them"
    return rows


def slack_thread_of(url):
    found = SLACK_PERMALINK.search(str(url or ""))
    if not found:
        return None, None
    root = urllib.parse.parse_qs(urllib.parse.urlparse(str(url)).query).get("thread_ts")
    return found.group(1), root[0] if root else f"{found.group(2)}.{found.group(3)}"


def todo_copy_of(todo, slack_rows):
    channel, root = slack_thread_of(todo.get("url"))
    if not channel:
        return None
    for m in slack_rows:
        if str(m.get("thread_id")).split("-")[0] != channel:
            continue
        if m.get("thread_id") in (channel, f"{channel}-{root}") or todo.get("last_message_at") in {f.get("t") for f in m.get("full") or []}:
            return m
    return None


def without_todo_copies(rows):
    slack_rows = [m for m in rows if m.get("source") == "slack"]
    out = []
    for m in rows:
        twin = todo_copy_of(m, slack_rows) if m.get("source") == "todo" else None
        if twin is None:
            out.append(m)
            continue
        if m.get("due") and not twin.get("due"):
            twin["due"], twin["due_why"] = m["due"], m.get("due_why") or ""
        if m.get("turn") == "me":
            twin["turn"], twin["new"] = "me", bool(twin.get("new") or m.get("new"))
            twin["act"], twin["score"] = max(twin["act"], m["act"]), max(twin["score"], m["score"])
    return out


def clean_full(messages):
    out = []
    for m in (messages or [])[-FULL_KEEP:]:
        text = re.sub(r"[\u034f\u00ad\u200b-\u200f\u2028\u2060\ufeff]", "", re.sub(r"<[^>]*>", " ", str(m.get("x") or "")))
        text = "\n".join(" ".join(line.split()) for line in text.splitlines())
        text = re.sub(r"\n{3,}", "\n\n", text).strip()
        if text:
            out.append({"f": str(m.get("f") or "")[:80], "t": m.get("t") or "", "x": text[:FULL_CHARS]})
    return out or None


def turn_of(x):
    if x.get("last_from_me"):
        return "them"
    full = x.get("full") or []
    last = full[-1] if full else None
    if last and last.get("f") and is_me(last.get("f")):
        return "them"
    if is_me(x.get("from")):
        return "them"
    if x.get("source") == "mail" and x.get("unread") is False:
        return "seen"
    return "me"


def answers(folder):
    out = {}
    for path in sorted(glob.glob(os.path.join(folder, "prio-judge-*.txt"))):
        with open(path) as handle:
            for row in parse_json(handle.read()).get("items", []):
                if isinstance(row, dict) and row.get("id"):
                    out[row["id"]] = row
    return out


def level(value):
    if isinstance(value, dict):
        probs = value.get("probs") or []
        try:
            probs = [max(0.0, float(p)) for p in probs][:5]
        except (TypeError, ValueError):
            return 0.0
        total = sum(probs)
        return round(sum(n * p for n, p in enumerate(probs)) / total, 2) if total else 0.0
    try:
        return max(0.0, min(4.0, float(value)))
    except (TypeError, ValueError):
        return 0.0


def tag_name(value):
    return re.sub(r"\s*\(.*?\)", "", str(value or "")).strip()[:30] or "Other"


def resolve_tag(raw_tag, row, account_map=None):
    tag = tag_name(raw_tag)
    account = str(row.get("account") or "").strip().lower()
    mapped = (profile.account_tags() if account_map is None else account_map).get(account)
    if mapped:
        if tag in ("", "Other"):
            return mapped
        if tag == "Tools" and (row.get("source") == "slack" or account != "whatsapp"):
            return mapped
    return tag


def parse_due(value):
    try:
        return date.fromisoformat(str(value)[:10])
    except ValueError:
        return None


def member_url(x):
    if x.get("url"):
        return x["url"]
    if x.get("source") == "mail":
        return f"https://mail.superhuman.com/{x['account']}/thread/{x['thread_id']}"
    return ""


def age_days(row, now):
    try:
        then = datetime.fromisoformat(str(row.get("last_message_at")).replace("Z", "+00:00"))
    except ValueError:
        return 0.0
    if then.tzinfo is None:
        then = then.replace(tzinfo=timezone.utc)
    return (now - then).total_seconds() / 86400


def is_new(row, now):
    try:
        then = datetime.fromisoformat(str(row.get("last_message_at")).replace("Z", "+00:00"))
    except ValueError:
        return False
    if then.tzinfo is None:
        then = then.replace(tzinfo=timezone.utc)
    hours = 48 if row.get("source") == "fireflies" else 24
    return (now - then).total_seconds() < hours * 3600 and row["u"] >= 1


def needs_action(a, x):
    return float(a.get("act", 0)) >= 0.5 or float(x.get("needs_reply") or 0) >= 0.5 or float(a.get("owes", 0)) >= 0.6


def honest_why(label, a, x):
    if not label or float(x.get("needs_reply") or 0) >= 0.5:
        return label
    yours = float(a.get("owes") or 0) >= 0.6 or float(a.get("act") or 0) >= 0.5
    plain = "action for you" if yours else "update"
    return " · ".join(plain if part in ("person waiting", "update") else part for part in str(label).split(" · "))


def is_resolved(a, x, promise_open):
    return x.get("source") in ("mail", "slack", "whatsapp") and settled(a, promise_open)


def settled(a, promise_open):
    if promise_open:
        return False
    if float(a.get("owes") or 0) >= 0.6 or float(a.get("act") or 0) >= 0.5:
        return False
    return float(a.get("resolved") or 0) >= 0.7


def is_case(x):
    return x.get("source") == "case" and x.get("urgency") in CASE_TIERS


def case_score(urgency, due, today):
    base = CASE_TIERS[urgency]["score"]
    if urgency == "fyi" or not due:
        return base
    if urgency == "now" and (due - today).days <= 7:
        return 100.0
    return deadline_score(base, due, today)


def case_row(x, now, today, acct_tags):
    due = parse_due(x.get("due"))
    row = {k: x.get(k) for k in ("source", "account", "thread_id", "subject", "from", "quote", "last_message_at", "unread", "text", "full")}
    row.update({k: v for k, v in CASE_TIERS[x["urgency"]].items() if k != "score"})
    row.update({"url": member_url(x), "why": x.get("why") or "finance alert", "noise": 0.0, "vip": None, "resolved": False, "turn": "me",
                "tag": x.get("tag") or resolve_tag(None, x, acct_tags), "due": due.isoformat() if due else None, "due_why": "",
                "case": " ".join(str(x.get("subject") or "").split())[:80], "score": case_score(x["urgency"], due, today)})
    row["new"] = is_new(row, now)
    row.update(latest_open([row]))
    return row


def build(rows, judged, now, today):
    out_rows = []
    acct_tags = profile.account_tags()
    for x in rows:
        a = judged.get(x["id"])
        if not is_case(x) and (not a or (x.get("source") == "fireflies" and age_days(x, now) > MEETING_DAYS)):
            continue
        for field in ("subject", "text"):
            if x.get(field):
                x[field] = " ".join(re.sub(r"<[^>]*>", " ", str(x[field])).split())
        x["full"] = clean_full(x.get("full"))
        if is_case(x):
            out_rows.append(case_row(x, now, today, acct_tags))
            continue
        u, i = level(a.get("u")), level(a.get("i"))
        try:
            mine = max(0.0, min(1.0, float(a.get("mine", 1))))
        except (TypeError, ValueError):
            mine = 1.0
        due = parse_due(a.get("due") or x.get("due"))
        turn = x.get("turn", "me")
        promise_open = float(a.get("own_promise", 0)) >= 0.6 and (turn != "them" or float(a.get("last_promise", 0)) >= 0.6)
        resolved = is_resolved(a, x, promise_open)
        if due and promise_open and (due - today).days <= 2:
            turn = "me"
        if turn != "me" and due and not x.get("due"):
            due = None
        if due and due < today and turn == "me":
            u = 4.0
        is_bot = bool(x.get("is_bot")) or bool(re.search(r"\bbot\b", str(x.get("from") or ""), re.I))
        if not resolved and not is_bot and x.get("reply_to_me") and turn == "me" and i >= 3 and is_new({"last_message_at": x.get("last_message_at"), "u": 1}, now):
            u = max(u, 4.0)
            mine = max(mine, 0.9)
        acting = needs_action(a, x)
        vip_window, vip_signal, vip_closed = VIP_DAYS, acting, resolved
        if x.get("source") == "hypertask":
            vip_window = HYPERTASK_VIP_DAYS
            vip_signal = acting or bool(x.get("mention")) or float(a.get("know", 0)) >= 0.5
            vip_closed = settled(a, promise_open)
        vip = not vip_closed and not is_bot and turn == "me" and vip_signal and direct(x) and profile.vip_regex().search(sender_name(x.get("from")) or "") and age_days(x, now) <= vip_window
        focus = focus_post(x)
        if not resolved and not is_bot and focus and waits_on_owner(focus, x) and not vip and acting and (mine >= 0.5 or bool(x.get("mention"))) and age_days({"last_message_at": focus["t"]}, now) <= VIP_DAYS:
            vip, turn = True, "me"
            x["from"] = focus["f"]
        if vip:
            u, i, mine = 4.0, 4.0, max(mine, 0.9)
        row = {k: x.get(k) for k in ("source", "account", "thread_id", "subject", "from", "why", "quote", "last_message_at", "unread", "noise", "text", "full")}
        row["vip"] = x.get("last_message_at") if vip else None
        row["resolved"] = resolved
        row["why"] = "resolved" if resolved else honest_why(row["why"], a, x)
        row.update({"url": member_url(x), "u": round(u), "i": round(i), "u_why": str(a.get("u_why") or "")[:60], "i_why": str(a.get("i_why") or "")[:60],
                    "mine": round(mine, 2), "act": round(max(float(a.get("act", mine)), 0.9 if vip else 0.0), 2), "know": round(float(a.get("know", 0)), 2),
                    "tag": resolve_tag(a.get("tag"), x, acct_tags), "due": due.isoformat() if due else None,
                    "due_why": str(a.get("due_why") or x.get("promise") or "")[:80],
                    "case": " ".join(str(x.get("subject") or "").split())[:80]})
        base = combined(u, i, mine)
        row["score"] = round((deadline_score(base, due, today) if turn == "me" else base) * TURN_FACTOR[turn], 1)
        row["turn"] = turn
        row["new"] = is_new(row, now) and turn == "me"
        row.update(latest_open([row]))
        out_rows.append(row)
    out_rows = without_todo_copies(one_per_chat(out_rows))
    for row in out_rows:
        row["pid"] = short_id(f"{row['account']}/{row['thread_id']}")
    out = sorted(out_rows, key=lambda r: (-r["score"], -r["i"], -r["u"]))
    vips = sorted((r for r in out if r.get("vip")), key=lambda r: r["vip"], reverse=True)
    return vips + [r for r in out if not r.get("vip")]


def latest_open(members):
    open_items = [m for m in members if m.get("turn") == "me" and m.get("source") not in ("fireflies", "hypertask")
                  and turn_of({"from": m.get("from")}) == "me"]
    if not open_items:
        return {"latest_in": None, "latest_from": None}
    newest = max(open_items, key=lambda m: m.get("last_message_at") or "")
    return {"latest_in": newest.get("last_message_at"), "latest_from": sender_name(newest.get("from"))}


def focus_post(x):
    if x.get("source") != "slack" or str(x.get("thread_id") or "").split("-")[0] not in profile.focus_channels():
        return None
    vip_re = profile.vip_regex()
    newest = None
    for m in x.get("full") or []:
        if is_me(m.get("f")):
            newest = None
        elif vip_re.search(str(m.get("f") or "")):
            newest = m
    return newest


def waits_on_owner(post, x):
    return (float(x.get("needs_reply") or 0) >= 0.5 or bool(x.get("mention")) or bool(x.get("reply_to_me"))
            or bool(profile.owner_regex().search(str(post.get("x") or ""))))


def direct(x):
    if x.get("source") == "whatsapp":
        return str(x.get("url") or "").startswith("https://wa.me/")
    if x.get("source") == "slack":
        newest = str(x.get("text") or "").split(" | ")[0]
        return str(x.get("subject") or "").startswith("dm:") or bool(x.get("mention")) or bool(profile.owner_regex().search(newest))
    return x.get("source") in ("mail", "hypertask")


def chat(x):
    if x.get("source") == "whatsapp":
        return True
    return x.get("source") == "slack" and str(x.get("subject") or "").startswith(("dm:", "group:"))


def conversation(x):
    if x.get("source") == "slack" and str(x.get("subject") or "").startswith(("dm:", "group:")):
        return f"slack-chat/{x.get('account')}/{str(x.get('subject')).lower()}"
    return f"{x.get('source')}/{x.get('account')}/{x.get('thread_id')}"


def merge_full(newest, older):
    if not older or not newest:
        return newest or older
    seen = {}
    for message in older + newest:
        seen[(message.get("f"), message.get("t"), message.get("x"))] = message
    return sorted(seen.values(), key=lambda m: str(m.get("t") or ""))[-FULL_KEEP:]


def one_per_chat(rows):
    newest, out = {}, []
    for row in sorted(rows, key=lambda r: r.get("last_message_at") or "", reverse=True):
        if not chat(row):
            out.append(row)
            continue
        key = conversation(row)
        seen = newest.get(key)
        if seen is None:
            newest[key] = row
            out.append(row)
            continue
        seen["full"] = merge_full(seen.get("full"), row.get("full"))
    return out


def sender_name(value):
    text = str(value or "").strip()
    if "<" in text:
        text = text.split("<")[0].strip().strip('"') or text
    return text.split("@")[0] if "@" in text else text


def short_id(text):
    return hashlib.sha1(text.encode()).hexdigest()[:5]


def has_inbox(thread):
    return any("INBOX" in (part.get("labels") or []) for part in [thread, *(thread.get("messages") or [])])


def partition_archived(rows, client=None):
    import superhuman
    from concurrent.futures import ThreadPoolExecutor
    try:
        client = client or superhuman.Client()
    except superhuman.SuperhumanError as error:
        print(f"inbox check skipped: {error}", file=sys.stderr)
        return rows, []
    mail = [x for x in rows if x.get("source") == "mail"]
    unreadable = (superhuman.SuperhumanError, OSError)

    def active(account):
        if not hasattr(client, "threads"):
            return set()
        try:
            return {(account, t.get("thread_id")) for t in client.threads(account, ["INBOX"], INBOX_LIMIT, pages=INBOX_PAGES)}
        except unreadable as error:
            print(f"inbox list failed, checking each thread: {error}", file=sys.stderr)
            return set()

    def archived(x):
        try:
            thread = client.thread(x["account"], x["thread_id"], VERIFY_MESSAGES)
        except unreadable:
            return False
        return not has_inbox(thread) and not thread.get("truncated")
    with ThreadPoolExecutor(6) as pool:
        listed = set().union(*pool.map(active, sorted({x["account"] for x in mail})))
        unlisted = [x for x in mail if (x["account"], x["thread_id"]) not in listed]
        gone = [x for x, a in zip(unlisted, pool.map(archived, unlisted)) if a]
    print(f"inbox check: {len(gone)} of {len(mail)} mail threads archived since collection, {len(unlisted)} checked one by one", file=sys.stderr)
    gone_ids = {id(x) for x in gone}
    return [x for x in rows if id(x) not in gone_ids], gone


def still_in_inbox(rows, client=None):
    return partition_archived(rows, client)[0]


def event_text(event):
    when = " to ".join(str(event[k]) for k in ("last_message_at", "end") if event.get(k))
    return " | ".join(part for part in (f"Calendar event {when}".strip(), str(event.get("why") or "")) if part)


def main():
    mode, folder = sys.argv[1], sys.argv[2]
    if mode != "merge":
        sys.exit("usage: prio.py merge <folder>")
    rows, archived = partition_archived(items(folder))
    judged = answers(folder)
    now = datetime.now(timezone.utc)
    today = datetime.now().astimezone().date()
    result = build(rows, judged, now, today)
    calendar = [x for x in load(os.path.join(folder, "ranked.json"), {"items": []})["items"] if x.get("source") == "calendar"]
    rules = profile.calendar_tag_rules()
    for event in calendar:
        people = ((event.get("from") or "") + " " + (event.get("subject") or "")).lower()
        event["tag"] = next((rule["tag"] for rule in rules if rule.get("match") and rule["match"].lower() in people), "Personal")
        event["text"] = event.get("text") or event_text(event)
    gone = [{"source": "mail", "account": x["account"], "thread_id": x["thread_id"], "why": "archived in mailbox"} for x in archived]
    with open(os.path.join(folder, "priorities.json"), "w") as handle:
        json.dump({"items": result + calendar, "judged": len(judged), "asked": len(rows), "archived": gone}, handle, indent=1)
    print(f"priorities {len(judged)} of {len(rows)} items judged, {len(result)} rows")


if __name__ == "__main__":
    main()
