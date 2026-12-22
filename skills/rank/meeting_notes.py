import re

import profile

GEMINI_SENDER = re.compile(r"gemini-notes@google(mail)?\.com", re.I)
MEET_SENDER = re.compile(r"(?:gemini|meeting|meet)[-_.]?notes?@(?:[a-z0-9-]+\.)*google(mail)?\.com", re.I)
NOTES_SUBJECT = re.compile(r"^\s*notes\s*(?::|from\b)", re.I)
HEADING = re.compile(r"(?im)^[ \t]*(?:suggested next steps|action items?)[ \t]*:?[ \t]*$")
INLINE_HEADING = re.compile(r"(?i)\b(?:suggested next steps|action items?)\b[ \t]*:?")
FOOTERS = ("notes by gemini", "is the content of this email helpful", "google llc")
OWNER = re.compile(r"\[([^\]\n]+)\]")
TASK_EDGES = " .;,-"


def is_meeting_notes(sender, subject):
    sender, subject = str(sender or ""), str(subject or "")
    if GEMINI_SENDER.search(sender):
        return True
    return bool(MEET_SENDER.search(sender) and NOTES_SUBJECT.match(subject))


def next_steps_section(text):
    body = str(text or "")
    match = HEADING.search(body) or INLINE_HEADING.search(body)
    if not match:
        return []
    rest = body[match.end():]
    low = rest.lower()
    for footer in FOOTERS:
        at = low.find(footer)
        if at >= 0:
            rest, low = rest[:at], low[:at]
    return [line.strip() for line in rest.splitlines() if line.strip()]


def valentin_tasks(text, owner_name=None, owner_full_name=None):
    owner_rx = profile.owner_regex(owner_name)
    actor_rx = profile.actor_regex(owner_name, owner_full_name)
    tasks = []
    for line in next_steps_section(text):
        owners = list(OWNER.finditer(line))
        if owners:
            for index, owner in enumerate(owners):
                if not owner_rx.search(owner.group(1)):
                    continue
                end = owners[index + 1].start() if index + 1 < len(owners) else len(line)
                task = line[owner.end():end].strip(TASK_EDGES)
                if task:
                    tasks.append(task)
            continue
        actor = actor_rx.match(line)
        if not actor:
            continue
        task = line[actor.end():].strip(TASK_EDGES)
        if task:
            tasks.append(task)
    return tasks


def format_tasks(subject, tasks):
    return f"Your meeting tasks from {subject}:\n" + "\n".join(f"- {task}" for task in tasks)


def ignored_answers():
    return {
        "category": {"value": "notification", "probs": {"notification": 1.0}},
        "needs_reply": {"p": 0.0},
        "urgency": {"probs": [1.0, 0.0, 0.0, 0.0, 0.0]},
        "real_person": {"p": 0.0},
        "money_or_deadline": {"p": 0.0},
        "security": {"p": 0.0},
        "client": {"p": 0.0},
        "noise": {"p": 1.0},
    }
