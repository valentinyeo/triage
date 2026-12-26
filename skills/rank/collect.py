import datetime
import json
import os
import re
import shlex
import shutil
import subprocess
import sys
import time
import urllib.parse

import profile

SLACK_HOURS = 72
SLACK_CAP = 120
MINE_PROJECTS = profile.mine_projects()
MINE_TEXT_CAP = 1500
BURST_GAP = 7200
DIRECT_KINDS = ("dm", "im", "mpdm", "group")
FULL_MESSAGES = 6
FULL_CAP = 1200
REMOTE_CHANNELS = os.environ.get("TRIAGE_REMOTE_CHANNELS") or ".local/state/inbox-rank/triage-channels.json"
REPO = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))
CHANNELS = profile.channels_path(REPO)
ME_SLACK = profile.my_slack_ids()
PINNED_BIN = os.path.expanduser("~/.local/state/inbox-rank/bin/triage-cli")
MINE_BIN = PINNED_BIN if os.access(PINNED_BIN, os.X_OK) else shutil.which("triage-cli") or "triage-cli"
HYPERTASK_CAP = 60
HYPERTASK_PROFILES_DIR = os.environ.get("HYPERTASK_PROFILES_DIR", os.path.expanduser("~/.config/triage-rank/hypertask-profiles"))
WHATSAPP_HOURS = 72
WHATSAPP_CAP = 40
HYPERTASK_SKIP = {"TaskMoved", "TaskMovedToInbox"}
TEXT_CAP = 700
WA_TEXT_CAP = 1500
WA_LINE_CAP = 1200
VOICE_BIN = "~/.local/state/inbox-rank/bin/triage-cli"
VOICE_HEAD = re.compile(r"^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ)  ")


def ssh_host():
    return os.environ.get("TRIAGE_SSH_HOST") or profile.ssh_host()


def run(args, env=None):
    done = subprocess.run(args, capture_output=True, text=True, timeout=180, env=env)
    if done.returncode != 0:
        raise RuntimeError(f"{args[0]} exit {done.returncode}")
    return done.stdout


def iso(epoch):
    return datetime.datetime.fromtimestamp(float(epoch), datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def format_reactions(reactions, my_users=None, owner_name=None):
    users_mine = profile.my_slack_ids() if my_users is None else set(my_users)
    owner = owner_name or profile.owner_name()
    parts = []
    for reaction in reactions or []:
        if not isinstance(reaction, dict):
            continue
        name = str(reaction.get("name") or "").strip()
        if not name:
            continue
        users = set(reaction.get("users") or [])
        if users - users_mine or (not users and (reaction.get("count") or 0) > 0):
            parts.append(f"other reacted :{name}:")
        if users & users_mine:
            parts.append(f"{owner} reacted :{name}:")
    return f" [{'; '.join(parts)}]" if parts else ""


def projects():
    return [line for line in run(["triage-cli", "projects"]).splitlines() if line and not line.startswith(" ")]


def slack():
    floor = time.time() - SLACK_HOURS * 3600
    mine_projects = profile.mine_projects()
    owner_full = profile.owner_full_name()
    threads = {}
    for project in projects():
        if project in mine_projects:
            continue
        try:
            rows = json.loads(run(["triage-cli", "slack", "inbox", project, "--limit", "60", "--json"])) or []
        except (RuntimeError, ValueError, subprocess.TimeoutExpired):
            continue
        for row in rows:
            message = row.get("message") or {}
            channel = row.get("channel") or {}
            if message.get("bot_id") or float(message.get("ts") or 0) < floor:
                continue
            root = message.get("thread_ts") or message.get("ts")
            key = f"{channel.get('channel')}-{root}"
            known = threads.get(key)
            if known and float(known["ts"]) >= float(message["ts"]):
                known["message_count"] += 1
                continue
            threads[key] = {
                "source": "slack",
                "account": channel.get("workspace") or project,
                "thread_id": key,
                "url": row.get("permalink") or "",
                "subject": f"#{channel.get('name')}",
                "from": row.get("sender") or message.get("username") or message.get("user") or "",
                "last_message_at": iso(message["ts"]),
                "message_count": (known["message_count"] + 1) if known else 1,
                "last_from_me": (row.get("sender") or "") == owner_full,
                "unread": None,
                "text": (row.get("text") or message.get("text") or "")[:TEXT_CAP],
                "ts": message["ts"],
            }
    for project in mine_projects:
        threads.update(slack_mine(project, floor))
    rows = sorted(threads.values(), key=lambda row: -float(row["ts"]))[:SLACK_CAP]
    for row in rows:
        del row["ts"]
    return rows


def muted_channels():
    try:
        with open(os.path.join(sys.argv[1], "labels.json")) as handle:
            labels = json.load(handle).get("labels", [])
    except (OSError, ValueError, IndexError):
        return set()
    return {row["thread_id"].split("-")[0] for row in labels
            if row.get("label") == "noise" and row["thread_id"][:1] in "CDG"}


def slack_thread_root(row):
    message = row["message"]
    if message.get("thread_ts"):
        return message["thread_ts"]
    query = urllib.parse.parse_qs(urllib.parse.urlparse(row.get("permalink") or "").query)
    return (query.get("thread_ts") or [message["ts"]])[0]


def slack_direct(row):
    return row.get("kind") in DIRECT_KINDS or row["channel"]["name"].startswith(("dm:", "mpdm-"))


def slack_groups(rows):
    rows = sorted(rows, key=lambda r: float(r["message"]["ts"]))
    roots = {(r["channel"]["channel"], slack_thread_root(r)) for r in rows if slack_thread_root(r) != r["message"]["ts"]}
    groups, burst = {}, {}
    for row in rows:
        channel, ts = row["channel"]["channel"], row["message"]["ts"]
        root = slack_thread_root(row)
        top_level = False
        if slack_direct(row):
            key = channel
        elif root != ts or (channel, ts) in roots or row["message"].get("reply_count"):
            key = f"{channel}-{root}"
            if root == ts:
                burst.pop(channel, None)
        else:
            last = burst.get(channel)
            same = last and last["sender"] == row.get("sender") and float(ts) - last["ts"] <= BURST_GAP
            key = last["key"] if same else f"{channel}-{ts}"
            burst[channel] = {"sender": row.get("sender"), "ts": float(ts), "key": key}
            top_level = True
        group = groups.setdefault(key, {"channel": row["channel"], "kind": row.get("kind"), "rows": [], "top_level": top_level})
        group["rows"].append(row)
    return groups


def slack_mine(project, floor):
    try:
        hits = json.loads(run([MINE_BIN, "slack", "mine", project, "--hours", str(SLACK_HOURS)])) or []
    except (RuntimeError, ValueError, subprocess.TimeoutExpired, OSError):
        return {}
    muted = muted_channels()
    me_slack = profile.my_slack_ids()
    owner_short = profile.owner_name()
    owner_full = profile.owner_full_name()
    owner_handle = owner_short.lower()
    mention_tag = "@" + owner_short
    groups = slack_groups([row for row in hits if float(row["message"]["ts"]) >= floor and row["channel"]["channel"] not in muted])
    out = {}
    for key, group in groups.items():
        rows = sorted(group["rows"], key=lambda r: -float(r["message"]["ts"]))
        name = group["channel"]["name"]
        if name.startswith("mpdm-"):
            people = [n for n in name[5:].rsplit("-", 1)[0].split("--") if n.lower() != owner_handle]
            name = "group:" + ", ".join(people)
        out[key] = {
            "source": "slack",
            "account": group["channel"].get("workspace") or project,
            "thread_id": key,
            "url": rows[0].get("permalink") or "",
            "subject": ("" if name.startswith(("dm:", "group:")) else "#") + name,
            "last_from_me": rows[0]["message"].get("user") in me_slack or rows[0].get("sender") == owner_full
            or any(me_slack & set(r.get("users") or []) for r in rows[0]["message"].get("reactions") or []),
            "mention": any(mention_tag in (r.get("text") or "") for r in rows),
            "top_level": group["top_level"],
            "reply_to_me": any(r["message"].get("user") in me_slack or r.get("sender") == owner_full for r in rows[1:]),
            "is_bot": bool(rows[0]["message"].get("bot_id")) or bool(re.search(r"\bbot\b", rows[0].get("sender") or "", re.I)),
            "from": rows[0].get("sender") or "",
            "last_message_at": rows[0]["time_utc"],
            "message_count": len(rows),
            "unread": None,
            "text": " | ".join(f"{r.get('sender')}: {' '.join((r.get('text') or '').split())[:600]}{format_reactions(r['message'].get('reactions'), me_slack, owner_short)}" for r in rows[:3])[:MINE_TEXT_CAP],
            "ts": rows[0]["message"]["ts"],
            "full": [{"f": r.get("sender") or "", "t": r.get("time_utc") or "", "x": (r.get("text") or "")[:FULL_CAP] + format_reactions(r["message"].get("reactions"), me_slack, owner_short)} for r in reversed(rows[:FULL_MESSAGES])],
        }
    return out


def whatsapp():
    host = ssh_host()
    channels_file = profile.channels_path(REPO)
    remote = os.environ.get("TRIAGE_REMOTE_CHANNELS") or REMOTE_CHANNELS
    if host:
        run(["ssh", "-o", "ConnectTimeout=10", host, "mkdir -p " + shlex.quote(os.path.dirname(remote))])
        run(["scp", "-q", "-o", "ConnectTimeout=10", channels_file, host + ":" + remote])
        channels_arg = remote
    else:
        channels_arg = channels_file
    owner = profile.owner_name()
    chats = {}
    for project in projects():
        try:
            rows = json.loads(run(["triage-cli", "whatsapp", "inbox", project, "--hours", str(WHATSAPP_HOURS), "--json",
                                   "--channels", channels_arg])) or []
        except (RuntimeError, ValueError, subprocess.TimeoutExpired):
            continue
        for row in rows:
            message = row.get("message") or {}
            chat = row.get("chat") or {}
            jid = chat.get("jid") or message.get("ChatJID") or ""
            account = chat.get("account") or message.get("account") or ""
            entry = chats.setdefault((account, jid), {"name": chat.get("name") or message.get("ChatName") or "", "messages": [], "reactions": {}})
            if message.get("ReactionToID"):
                target = str(message.get("ReactionToID"))
                entry["reactions"].setdefault(target, []).append((bool(message.get("FromMe")), str(message.get("Text") or "").strip()))
            else:
                entry["messages"].append(message)
    rows = []
    for (account, jid), chat in chats.items():
        if not chat["messages"]:
            continue
        messages = sorted(chat["messages"], key=lambda message: message.get("Timestamp") or "")
        add_voice_text(account, chat["name"], messages[-FULL_MESSAGES:])
        last = messages[-1]
        inbound = [message for message in messages if not message.get("FromMe")]
        number = jid.split("@")[0]
        reactions = chat.get("reactions") or {}

        def reaction_text(message):
            key = message.get("ID") or message.get("MessageID") or message.get("id")
            if not key:
                return ""
            parts = []
            for from_me, emoji in reactions.get(str(key), []):
                if emoji:
                    parts.append(f"{owner if from_me else 'other'} reacted {emoji}")
            return f" [{'; '.join(parts)}]" if parts else ""

        lines = [f"{owner if message.get('FromMe') else message.get('SenderName') or chat['name']}: {(message.get('Text') or '[' + (message.get('MediaType') or 'media') + ']')}{reaction_text(message)}" for message in messages[-4:]]
        rows.append({
            "source": "whatsapp",
            "account": "whatsapp",
            "thread_id": "wa-" + "".join(char if char.isalnum() else "-" for char in f"{account}-{number}"),
            "last_from_me": bool(last.get("FromMe")),
            "url": "https://web.whatsapp.com/" if jid.endswith("@g.us") or not number.isdigit() else f"https://wa.me/{number}",
            "subject": chat["name"] or number,
            "from": owner if last.get("FromMe") else (inbound[-1].get("SenderName") if inbound else "") or chat["name"],
            "last_message_at": last.get("Timestamp") or "",
            "message_count": len(messages),
            "unread": None,
            "text": recent_text(lines),
            "full": [{"f": owner if m.get("FromMe") else m.get("SenderName") or chat["name"], "t": m.get("Timestamp") or "",
                      "x": (m.get("Text") or "[" + (m.get("MediaType") or "media") + "]")[:FULL_CAP] + reaction_text(m)} for m in messages[-FULL_MESSAGES:]],
        })
    return sorted(rows, key=lambda row: row["last_message_at"], reverse=True)[:WHATSAPP_CAP]


def recent_text(lines):
    kept, size = [], 0
    for line in reversed(lines):
        line = line[:WA_LINE_CAP]
        if kept and size + len(line) > WA_TEXT_CAP:
            break
        kept.insert(0, line)
        size += len(line) + 3
    return " | ".join(kept)


def voice_notes(account, name, count):
    host = ssh_host()
    if not host:
        return {}
    command = f"timeout 240 {VOICE_BIN} whatsapp voices {shlex.quote(name)} --account {shlex.quote(account)} --limit {count}"
    try:
        out = run(["ssh", "-o", "ConnectTimeout=10", host, command])
    except (RuntimeError, subprocess.TimeoutExpired):
        return {}
    notes, stamp = {}, None
    for line in out.splitlines():
        head = VOICE_HEAD.match(line)
        if head:
            stamp = head.group(1)
            notes[stamp] = []
        elif stamp and line.strip():
            notes[stamp].append(line.strip())
    return {k: " ".join(v) for k, v in notes.items() if v}


def add_voice_text(account, name, messages):
    audio = [m for m in messages if (m.get("MediaType") or "").lower() == "audio"]
    if not audio or not name or not account:
        return
    notes = voice_notes(account, name, min(5, len(audio)))
    for m in audio:
        said = notes.get((m.get("Timestamp") or "")[:19] + "Z")
        if said:
            m["Text"] = "[voice note] " + said


def hypertask_profiles():
    try:
        names = sorted(os.listdir(HYPERTASK_PROFILES_DIR))
    except OSError:
        return []
    homes = [(name, os.path.join(HYPERTASK_PROFILES_DIR, name)) for name in names]
    return [(name, home) for name, home in homes if os.path.isfile(os.path.join(home, ".hypertask", "config.json"))]


def hypertask():
    accounts = [("hypertask", None)] + [(name, dict(os.environ, HOME=home)) for name, home in hypertask_profiles()]
    rows, failed = [], 0
    for account, env in accounts:
        try:
            rows += hypertask_inbox_for(account, env)
        except (RuntimeError, ValueError, subprocess.TimeoutExpired, OSError) as problem:
            failed += 1
            print(f"hypertask {account} failed: {type(problem).__name__}", file=sys.stderr)
    if failed == len(accounts):
        raise RuntimeError("every Hypertask account failed")
    return rows


def hypertask_inbox_for(account, env=None):
    data = json.loads(run(["hypertask", "--json", "inbox", "list"], env=env))
    owner = profile.owner_regex()
    tasks = {}
    for note in data.get("user_notifications") or []:
        if note.get("archivedAt") or note.get("type") in HYPERTASK_SKIP:
            continue
        task = note.get("task") or {}
        key = str(note.get("taskId") or note.get("id"))
        known = tasks.get(key)
        comment = note.get("comment") or {}
        body = comment.get("text") or note.get("message") or ""
        mentioned = "mention" in str(note.get("type") or "").lower() or bool(owner.search(body))
        if known and known["last_message_at"] >= (note.get("createdAt") or ""):
            known["message_count"] += 1
            known["unread"] = known["unread"] or not note.get("seen")
            known["mention"] = known["mention"] or mentioned
            if body and len(known["full"]) < FULL_MESSAGES:
                who = (note.get("fromUser") or note.get("fromAgent") or {}).get("displayName") or ""
                known["full"].insert(0, {"f": who, "t": note.get("createdAt") or "", "x": body[:FULL_CAP]})
            continue
        actor = note.get("fromUser") or note.get("fromAgent") or {}
        project = note.get("projectId") or task.get("projectId")
        number = task.get("ticketNumber")
        anchor = f"#comment-{comment['id']}" if comment.get("id") else ""
        tasks[key] = {
            "source": "hypertask",
            "account": account,
            "thread_id": f"task-{key}",
            "url": f"https://app.hypertask.ai/detail/project-{project}/{number}{anchor}" if project and number else "https://app.hypertask.ai/inbox",
            "subject": task.get("title") or note.get("type") or "",
            "from": actor.get("displayName") or "",
            "last_message_at": note.get("createdAt") or "",
            "message_count": (known["message_count"] + 1) if known else 1,
            "unread": (known["unread"] if known else False) or not note.get("seen"),
            "mention": bool((known or {}).get("mention")) or mentioned,
            "is_bot": bool(note.get("fromAgent") and not note.get("fromUser")),
            "text": f"{note.get('type')}: {body[:TEXT_CAP]}",
            "full": (known or {}).get("full", []) + ([{"f": actor.get("displayName") or "", "t": note.get("createdAt") or "", "x": body[:FULL_CAP]}]
                                                      if body else []),
        }
    return sorted(tasks.values(), key=lambda row: row["last_message_at"], reverse=True)[:HYPERTASK_CAP]


def main():
    out = sys.argv[1]
    for name, collect in (("slack", slack), ("whatsapp", whatsapp), ("hypertask", hypertask)):
        try:
            rows = collect()
            error = None
        except Exception as problem:
            rows, error = [], type(problem).__name__
        with open(os.path.join(out, f"collected-{name}.json"), "w") as handle:
            json.dump({"account": name, "error": error, "items": rows}, handle)
        print(f"{name} {len(rows)}{' error ' + error if error else ''}")


if __name__ == "__main__":
    main()
