import datetime
import json
import os
import subprocess
import sys

import identities
import jev
import meeting_invites
import meeting_notes
import profile
import superhuman

HERE = os.path.dirname(os.path.abspath(__file__))
ME = identities.my_emails()
KEEP = ("source", "url", "subject", "from", "last_message_at", "message_count", "unread")
CALENDARS = tuple(profile.calendars())
FLAGS = (("needs_reply", "waiting on you"), ("money_or_deadline", "money or deadline"), ("client", "client"), ("security", "security"))
NOTES_LIMIT = 20000
NOTES_WHY = "meeting notes (no tasks for you)"
PAST_INVITE_WHY = "past meeting invitation"


def questions():
    with open(os.path.join(HERE, "questions.json")) as handle:
        return json.load(handle)["questions"]


def why(answers):
    parts = [label for key, label in FLAGS if answers.get(key, {}).get("p", 0) >= 0.6]
    category = (answers.get("category") or {}).get("value")
    return " · ".join(([category.replace("_", " ")] if category else []) + parts)


def my_emails():
    return identities.my_emails()


def sender(thread):
    msgs = thread.get("messages") or []
    last = msgs[-1] if msgs else {}
    me = my_emails()
    return last.get("from") or next((p for p in thread.get("participants") or [] if p not in me), "")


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
            a, label = meeting_notes.ignored_answers(), skip
        else:
            a, label = answers[nxt], None
            nxt += 1
        if "error" in a:
            continue
        items.append({"thread_id": t["thread_id"], "subject": t.get("subject"), "from": s["from"], "last_message_at": t.get("last_message_at"),
                      "message_count": t.get("message_count"), "unread": "UNREAD" in (t.get("labels") or []), "answers": a, "why": label or why(a)})
    errors = sum(1 for a in answers if "error" in a)
    json.dump({"account": account, "judged_at": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds"),
               "error": f"{errors} Jev errors" if errors and not items else None, "items": items}, open(out, "w"))


def messages(name, folder):
    with open(os.path.join(folder, f"collected-{name}.json")) as handle:
        rows = json.load(handle)["items"]
    today = datetime.date.today().isoformat()
    states = [dict({k: v for k, v in r.items() if k != "url"}, today=today) for r in rows]
    answers = jev.decide_all(states, questions())
    items = []
    for r, a in zip(rows, answers):
        if "error" in a:
            continue
        item = {k: r.get(k) for k in KEEP}
        item.update({"thread_id": r["thread_id"], "account": r["account"], "answers": a, "why": why(a)})
        items.append(item)
    json.dump({"account": name, "items": items, "error": None if items or not rows else "Jev gave no answers"},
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
