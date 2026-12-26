import datetime
import json
import os
import re
import subprocess
import sys

import identities
import jev
import meeting_invites
import meeting_notes
import phishing
import profile
import superhuman

HERE = os.path.dirname(os.path.abspath(__file__))
ME = identities.my_emails()
KEEP = ("source", "url", "subject", "from", "last_message_at", "message_count", "unread", "is_bot")
CALENDARS = tuple(profile.calendars())
FLAGS = (("needs_reply", "waiting on you"), ("money_or_deadline", "money or deadline"), ("client", "client"), ("security", "security"))
NOTES_LIMIT = 20000
NOTES_WHY = "meeting notes (no tasks for you)"
PAST_INVITE_WHY = "past meeting invitation"
PHISHING_WHY = "suspected phishing (spoofed sender)"
BOT_NAME = re.compile(r"\bbot\b", re.I)
BOT_REAL_PERSON_CEILING = 0.35
PERSON_CATEGORIES = {"person_waiting", "client_update"}
ORDER_WHY = "automated order notification"
ORDER_SENDER = re.compile(r"zapier|shopify|woocommerce|stripe|webhook|\bbot\b", re.I)
ORDER_TEXT = re.compile(r"\bnew order\b|\border\s*#|\bcart total\b|\bitems in order\b|\border (?:received|placed)\b", re.I)
ORDER_PROBLEM = re.compile(r"\b(?:bug|error|failed|failure|broken|refund|chargeback|dispute|fraud|cancelled|canceled|out of stock"
                           r"|missing|urgent|help|issue|problem|stuck)", re.I)


def is_bot_item(sender_name, item=None, answers=None):
    if isinstance(item, dict) and item.get("is_bot"):
        return True
    if BOT_NAME.search(str(sender_name or "")):
        return True
    if isinstance(answers, dict):
        real_person = float((answers.get("real_person") or {}).get("p", 1.0))
        category = (answers.get("category") or {}).get("value")
        if real_person < BOT_REAL_PERSON_CEILING and category in PERSON_CATEGORIES:
            return True
    return False


def normalize_bot_answers(answers, sender_name, item=None):
    if not isinstance(answers, dict) or "error" in answers:
        return answers
    if not is_bot_item(sender_name, item, answers):
        return answers
    out = dict(answers)
    cat = dict(out.get("category") or {})
    probs = {k: v for k, v in (cat.get("probs") or {}).items() if k not in PERSON_CATEGORIES}
    current = cat.get("value")
    if current in PERSON_CATEGORIES or not current:
        picked = max(probs, key=probs.get) if probs else "notification"
        cat["value"] = picked
        cat["probs"] = probs or {picked: 1.0}
        out["category"] = cat
    real_p = float((out.get("real_person") or {}).get("p", 0.0))
    out["real_person"] = {"p": min(real_p, 0.1)}
    out["needs_reply"] = {"p": 0.0}
    money_p = float((out.get("money_or_deadline") or {}).get("p", 0.0))
    security_p = float((out.get("security") or {}).get("p", 0.0))
    if money_p < 0.6 and security_p < 0.6:
        noise_p = float((out.get("noise") or {}).get("p", 0.0))
        client_p = float((out.get("client") or {}).get("p", 0.0))
        out["noise"] = {"p": max(noise_p, 0.7)}
        out["client"] = {"p": min(client_p, 0.2)}
    return out


def is_automated_order_post(item):
    if item.get("source") != "slack" or item.get("mention") or item.get("reply_to_me") or item.get("last_from_me"):
        return False
    posts = [(m.get("f") or "", m.get("x") or "") for m in item.get("full") or []]
    posts = posts or [(item.get("from") or "", item.get("text") or "")]
    if (item.get("message_count") or 0) > len(posts) and not item.get("top_level"):
        return False
    senders = {sender_name for sender_name, _ in posts}
    known_bot = item.get("is_bot") and len(senders) == 1
    if not known_bot and not all(ORDER_SENDER.search(sender_name) for sender_name in senders):
        return False
    body = "\n".join(post for _, post in posts)
    return bool(ORDER_TEXT.search(body)) and not ORDER_PROBLEM.search(body)


def order_answers():
    return dict(meeting_notes.ignored_answers(), category={"value": "receipt", "probs": {"receipt": 1.0}})


def questions():
    with open(os.path.join(HERE, "questions.json")) as handle:
        return json.load(handle)["questions"]


def why(answers):
    parts = [label for key, label in FLAGS if answers.get(key, {}).get("p", 0) >= 0.6]
    category = (answers.get("category") or {}).get("value")
    if category == "person_waiting" and float((answers.get("needs_reply") or {}).get("p", 0)) < 0.5:
        return " · ".join(parts) or "update"
    return " · ".join(([category.replace("_", " ")] if category else []) + parts)


def my_emails():
    return identities.my_emails()


def sender(thread):
    msgs = thread.get("messages") or []
    last = msgs[-1] if msgs else {}
    me = my_emails()
    return last.get("from") or next((p for p in thread.get("participants") or [] if p not in me), "")


def is_phishing(thread):
    who = sender(thread)
    if "SENT" in (thread.get("labels") or []) or meeting_notes.is_meeting_notes(who, thread.get("subject")):
        return False
    return phishing.is_brand_phishing(who, thread.get("subject"), superhuman.plain(thread.get("snippet"), 600),
                                      message_count=thread.get("message_count"),
                                      own_domains=phishing.company_domains(my_emails()))


def notes_tasks(client, account, thread):
    try:
        full = client.thread(account, thread["thread_id"], 2)
    except superhuman.SuperhumanError:
        return None
    body = " ".join(str(m.get("body") or m.get("snippet") or "") for m in full.get("messages") or [])
    return meeting_notes.valentin_tasks(superhuman.plain(body, NOTES_LIMIT))


def mail(account, out, limit):
    now = datetime.datetime.now(datetime.timezone.utc)
    today = datetime.date.today().isoformat()
    try:
        client = superhuman.Client()
        threads = client.threads(account, ["INBOX"], limit, pages=2)
    except superhuman.SuperhumanError as error:
        json.dump({"account": account, "error": str(error), "items": []}, open(out, "w"))
        return
    states, ignored = [], []
    for t in threads:
        who = sender(t)
        past_invite = meeting_invites.is_past_invitation(t.get("subject"), now=now, message_count=t.get("message_count"))
        tasks = None
        if past_invite:
            try:
                client.archive(account, t["thread_id"])
            except superhuman.SuperhumanError as error:
                print(f"archive {t['thread_id']} failed: {error}", file=sys.stderr)
            skip_why = PAST_INVITE_WHY
        else:
            tasks = notes_tasks(client, account, t) if meeting_notes.is_meeting_notes(who, t.get("subject")) else None
            skip_why = NOTES_WHY if tasks is not None and not tasks else None
        if skip_why is None and is_phishing(t):
            skip_why = PHISHING_WHY
        snippet = superhuman.plain(t.get("snippet"), 600)
        if tasks:
            snippet = meeting_notes.format_tasks(t.get("subject") or "Meeting", tasks)
        ignored.append(skip_why)
        states.append({"today": today, "account": account, "subject": t.get("subject"), "from": who,
                       "participants": t.get("participants"), "labels": t.get("labels"), "message_count": t.get("message_count"),
                       "last_message_at": t.get("last_message_at"), "last_sender_is_me": who in my_emails(),
                       "snippet": snippet})
    answers = jev.decide_all([s for s, skip in zip(states, ignored) if not skip], questions())
    items, nxt = [], 0
    for t, s, skip in zip(threads, states, ignored):
        if skip:
            a = phishing.phishing_answers() if skip == PHISHING_WHY else meeting_notes.ignored_answers()
            label = skip
        else:
            a, label = answers[nxt], None
            nxt += 1
        if "error" in a:
            continue
        if not skip:
            a = normalize_bot_answers(a, s["from"], t)
        items.append({"thread_id": t["thread_id"], "subject": t.get("subject"), "from": s["from"], "last_message_at": t.get("last_message_at"),
                      "message_count": t.get("message_count"), "unread": "UNREAD" in (t.get("labels") or []), "answers": a, "why": label or why(a)})
    errors = sum(1 for a in answers if "error" in a)
    json.dump({"account": account, "judged_at": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds"),
               "error": f"{errors} Jev errors" if errors and not items else None, "items": items}, open(out, "w"))


def messages(name, folder):
    with open(os.path.join(folder, f"collected-{name}.json")) as handle:
        rows = json.load(handle)["items"]
    today = datetime.date.today().isoformat()
    orders = [is_automated_order_post(r) for r in rows]
    states = [dict({k: v for k, v in r.items() if k != "url"}, today=today) for r, order in zip(rows, orders) if not order]
    answers = jev.decide_all(states, questions())
    judged = iter(answers)
    items = []
    for r, order in zip(rows, orders):
        a = order_answers() if order else next(judged)
        if "error" in a:
            continue
        if not order:
            a = normalize_bot_answers(a, r.get("from"), r)
        item = {k: r.get(k) for k in KEEP}
        item.update({"thread_id": r["thread_id"], "account": r["account"], "answers": a, "why": ORDER_WHY if order else why(a)})
        items.append(item)
    unanswered = bool(answers) and all("error" in a for a in answers)
    json.dump({"account": name, "items": items, "error": "Jev gave no answers" if unanswered else None},
              open(os.path.join(folder, f"{name}.json"), "w"))


def calendar(folder):
    start = datetime.datetime.now().astimezone().replace(hour=0, minute=0, second=0, microsecond=0)
    end = start + datetime.timedelta(days=2)
    env = dict(os.environ, GOOGLE_WORKSPACE_CLI_CONFIG_DIR=os.path.expanduser("~/.config/gws-personal"),
               GOOGLE_WORKSPACE_CLI_KEYRING_BACKEND="file")
    for account in profile.calendars():
        params = {"calendarId": account, "timeMin": start.isoformat(), "timeMax": end.isoformat(), "singleEvents": True,
                  "orderBy": "startTime", "maxResults": 50}
        done = subprocess.run(["gws", "calendar", "events", "list", "--params", json.dumps(params)],
                              capture_output=True, text=True, env=env, timeout=120)
        events, error = [], None
        try:
            data = json.loads(done.stdout[done.stdout.find("{"):])
            for e in data.get("items", []):
                if e.get("status") == "cancelled" or any(a.get("self") and a.get("responseStatus") == "declined" for a in e.get("attendees", [])):
                    continue
                all_day = "date" in e.get("start", {})
                events.append({"id": e["id"], "start": e["start"].get("dateTime") or e["start"].get("date"),
                               "end": e["end"].get("dateTime") or e["end"].get("date"), "all_day": all_day,
                               "title": e.get("summary") or "(no title)",
                               "attendees": [a["email"] for a in e.get("attendees", []) if not a.get("self") and a.get("email")],
                               "link": e.get("hangoutLink") or ""})
        except (ValueError, KeyError):
            error = f"calendar read failed (exit {done.returncode})"
        name = "".join(c if c.isalnum() else "-" for c in account.lower()) + "-"
        json.dump({"account": account, "error": error, "events": events}, open(os.path.join(folder, f"calendar-{name}.json"), "w"))


def main():
    mode = sys.argv[1]
    if mode == "mail":
        mail(sys.argv[2], sys.argv[3], int(sys.argv[4]))
    elif mode == "messages":
        messages(sys.argv[2], sys.argv[3])
    elif mode == "calendar":
        calendar(sys.argv[2])
    jev.report(f"{mode} {sys.argv[2]}")


if __name__ == "__main__":
    main()
