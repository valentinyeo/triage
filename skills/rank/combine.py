import argparse
import glob
import json
import hashlib
import os
import re

import profile

WEIGHTS = {
    "needs_reply": 0.32,
    "urgency": 0.20,
    "real_person": 0.12,
    "money_or_deadline": 0.14,
    "security": 0.06,
    "client": 0.16,
}
NOISE_DAMPING = 0.85
READ_DAMPING = 0.2
PRIORITY_FILE = os.path.join(os.path.dirname(os.path.abspath(__file__)), "priority.json")


def load_priority(path=None):
    if path is not None:
        with open(path) as handle:
            return json.load(handle)
    data = profile.priority()
    if (data.get("source") or data.get("people")) or not os.path.isfile(PRIORITY_FILE):
        return data
    with open(PRIORITY_FILE) as handle:
        return json.load(handle)


def priority_factor(priority, source, sender, needs_reply=1.0):
    factor = priority.get("source", {}).get(source, 1.0)
    text = (sender or "").lower()
    for rule in priority.get("people", []):
        if rule.get("source") not in (None, source):
            continue
        if re.search(r"(?<![a-z])" + re.escape(rule["match"].lower()) + r"(?![a-z])", text):
            boost = rule["factor"]
            factor *= boost if boost < 1 else 1 + (boost - 1) * (0.4 + 0.6 * needs_reply)
    return factor


BANDS = ((0.8, "sure"), (0.5, "likely"), (0.0, "unsure"))


def p(answers, key):
    return float(answers.get(key, {}).get("p", 0.0))


def urgency_position(answers):
    probs = answers.get("urgency", {}).get("probs") or [1, 0, 0, 0, 0]
    total = sum(probs) or 1.0
    top = len(probs) - 1
    return sum(i * v for i, v in enumerate(probs)) / (total * top)


def confidence(answers):
    probs = answers.get("category", {}).get("probs") or {}
    best = max(probs.values()) if probs else 0.0
    spread = abs(p(answers, "needs_reply") - 0.5) * 2
    return round((best + spread) / 2, 2)


def band(value):
    for floor, name in BANDS:
        if value >= floor:
            return name
    return "unsure"


def score(answers, unread=None):
    parts = {key: p(answers, key) for key in WEIGHTS if key != "urgency"}
    parts["urgency"] = urgency_position(answers)
    raw = sum(WEIGHTS[key] * parts[key] for key in WEIGHTS)
    damped = raw * (1 - NOISE_DAMPING * p(answers, "noise") * (1 - p(answers, "client")))
    if unread is False:
        damped *= 1 - READ_DAMPING * (1 - p(answers, "needs_reply"))
    return round(100 * damped, 1)


def load(folder, priority=None):
    priority = load_priority() if priority is None else priority
    rows = []
    errors = []
    for path in sorted(glob.glob(os.path.join(folder, "*.json"))):
        if os.path.basename(path) == "ranked.json" or os.path.basename(path).startswith(("collected-", "calendar-")):
            continue
        with open(path) as handle:
            data = json.load(handle)
        if data.get("error"):
            errors.append({"account": data.get("account"), "error": data["error"]})
        for item in data.get("items", []):
            answers = item.get("answers", {})
            conf = confidence(answers)
            account = item.get("account") or data.get("account")
            source = item.get("source") or "mail"
            unread = item.get("unread")
            rows.append({
                "score": min(100.0, round(score(answers, unread) * priority_factor(priority, source, item.get("from"), p(answers, "needs_reply")), 1)),
                "source": source,
                "unread": unread,
                "url": item.get("url") or f"https://mail.superhuman.com/{account}/thread/{item.get('thread_id')}",
                "confidence": conf,
                "band": band(conf),
                "account": account,
                "category": answers.get("category", {}).get("value"),
                "subject": item.get("subject"),
                "from": item.get("from"),
                "last_message_at": item.get("last_message_at"),
                "thread_id": item.get("thread_id"),
                "why": item.get("why"),
                "needs_reply": p(answers, "needs_reply"),
                "noise": p(answers, "noise"),
            })
    rows.sort(key=lambda row: (-row["score"], row["last_message_at"] or ""))
    rows.extend(load_calendar(folder, errors))
    return rows, errors


def load_calendar(folder, errors):
    events = {}
    for path in sorted(glob.glob(os.path.join(folder, "calendar-*.json"))):
        with open(path) as handle:
            data = json.load(handle)
        account = data.get("account") or ""
        if data.get("error"):
            errors.append({"account": "calendar " + account, "error": data["error"]})
        for event in data.get("events", []):
            start = event.get("start") or ""
            title = event.get("title") or "(no title)"
            if (title, start) in events:
                continue
            ident = hashlib.sha1(f"{account}/{event.get('id')}/{start}".encode()).hexdigest()[:16]
            events[(title, start)] = {
                "score": 0.0,
                "source": "calendar",
                "unread": None,
                "url": event.get("link") or f"https://calendar.google.com/calendar/u/?authuser={account}",
                "account": "calendar",
                "cal_account": account,
                "subject": title,
                "from": ", ".join((event.get("attendees") or [])[:6]),
                "why": "",
                "last_message_at": start,
                "end": event.get("end") or "",
                "all_day": bool(event.get("all_day")),
                "thread_id": "cal-" + ident,
                "noise": 0.0,
                "needs_reply": 0.0,
                "confidence": 1.0,
                "band": "sure",
                "category": "meeting",
            }
    return sorted(events.values(), key=lambda row: row["last_message_at"])


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("folder")
    parser.add_argument("--top", type=int, default=15)
    args = parser.parse_args()
    rows, errors = load(args.folder)
    with open(os.path.join(args.folder, "ranked.json"), "w") as handle:
        json.dump({"items": rows, "errors": errors}, handle, indent=1)
    for index, row in enumerate(rows[: args.top], 1):
        print(f"{index:>2} {row['score']:>5} {row['band']:<6} {row['category'] or '-':<16} "
              f"{(row['account'] or '').split('@')[-1]:<14} {(row['subject'] or '')[:60]} | {row['why']}")
    noise = sum(1 for row in rows if row["noise"] >= 0.8)
    print(f"total {len(rows)} | archive-safe (noise >= 0.8) {noise} | account errors {len(errors)}")
    for error in errors:
        print(f"error {error['account']}: {error['error']}")


if __name__ == "__main__":
    main()
