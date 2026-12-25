import json
import os
import re

PROFILE_PATH = os.environ.get("TRIAGE_RANK_PROFILE") or os.path.expanduser("~/.config/triage/rank-profile.json")
CONFIG_DIR = os.path.expanduser("~/.config/triage")
BADGE_COLOR = re.compile(r"^#[0-9a-fA-F]{3,8}$")
BADGE_ICONS = ("data:image/svg+xml;base64,", "data:image/png;base64,")
DEFAULT_PROFILE = {
    "accounts": [],
    "calendars": [],
    "owner_name": "Owner",
    "owner_full_name": "Owner",
    "my_names": [],
    "my_slack_ids": [],
    "mine_projects": [],
    "ssh_host": "",
    "triage_web_api_url": "",
    "pecunia_url": "",
    "vip_pattern": "",
    "focus_channels": [],
    "context": "Inbox ranking for the workspace owner.",
    "tags": {
        "Work": "Work threads",
        "Personal": "Personal threads",
        "Other": "Everything else",
    },
    "calendar_tag_rules": [],
    "account_tags": {},
    "tag_badges": {},
    "priority": {"source": {}, "people": []},
}


def load_profile(path=None):
    target = path or os.environ.get("TRIAGE_RANK_PROFILE") or PROFILE_PATH
    data = dict(DEFAULT_PROFILE)
    data["tags"] = dict(DEFAULT_PROFILE["tags"])
    data["priority"] = {"source": {}, "people": []}
    if target and os.path.isfile(target):
        with open(target) as handle:
            loaded = json.load(handle)
        if isinstance(loaded, dict):
            data.update(loaded)
    return data


def accounts(path=None):
    return list(load_profile(path).get("accounts") or [])


def calendars(path=None):
    return list(load_profile(path).get("calendars") or [])


def owner_name(path=None):
    return str(load_profile(path).get("owner_name") or "Owner")


def owner_full_name(path=None):
    value = load_profile(path).get("owner_full_name")
    return str(value) if value else owner_name(path)


def my_emails(path=None):
    return set(accounts(path))


def my_names(path=None):
    return set(load_profile(path).get("my_names") or [])


def my_slack_ids(path=None):
    return set(load_profile(path).get("my_slack_ids") or [])


def mine_projects(path=None):
    return tuple(load_profile(path).get("mine_projects") or [])


def ssh_host(path=None):
    return str(load_profile(path).get("ssh_host") or "")


def triage_web_api_url(path=None):
    return str(load_profile(path).get("triage_web_api_url") or "")


def pecunia_url(path=None):
    return str(load_profile(path).get("pecunia_url") or "").strip()


def vip_regex(path=None):
    pattern = str(load_profile(path).get("vip_pattern") or "").strip()
    return re.compile(pattern, re.I) if pattern else re.compile(r"(?!)")


def owner_regex(name=None, path=None):
    target = str(name or owner_name(path)).strip()
    return re.compile(r"\b" + re.escape(target) + r"\b", re.I) if target else re.compile(r"(?!)")


def actor_regex(name=None, full_name=None, path=None):
    first = str(name or owner_name(path)).strip()
    full = str(full_name or owner_full_name(path)).strip()
    rest = full[len(first):].strip() if full.lower().startswith(first.lower()) else ""
    tail = r"(?:\s+" + re.escape(rest) + r")?" if rest else ""
    return re.compile(r"(?i)^[-*\u2022\s]*" + re.escape(first) + tail + r"\s*(?:will\b|is going to\b|to\b|:)")


def focus_channels(path=None):
    return set(load_profile(path).get("focus_channels") or [])


def context(path=None):
    return str(load_profile(path).get("context") or DEFAULT_PROFILE["context"])


def tags(path=None):
    raw = load_profile(path).get("tags")
    return dict(raw) if isinstance(raw, dict) and raw else dict(DEFAULT_PROFILE["tags"])


def calendar_tag_rules(path=None):
    raw = load_profile(path).get("calendar_tag_rules")
    return list(raw) if isinstance(raw, list) else []


def account_tags(path=None):
    raw = load_profile(path).get("account_tags")
    if not isinstance(raw, dict):
        return {}
    pairs = ((account.strip().lower(), tag.strip()) for account, tag in raw.items() if isinstance(tag, str))
    return {account: tag for account, tag in pairs if account and tag}


def badge(raw):
    if not isinstance(raw, dict):
        return {}
    out = {key: raw[key] for key in ("bg", "fg") if isinstance(raw.get(key), str) and BADGE_COLOR.fullmatch(raw[key])}
    if isinstance(raw.get("icon"), str) and raw["icon"].startswith(BADGE_ICONS):
        out["icon"] = raw["icon"]
    return out


def tag_badges(path=None):
    raw = load_profile(path).get("tag_badges")
    if not isinstance(raw, dict):
        return {}
    badges = ((tag.strip(), badge(value)) for tag, value in raw.items())
    return {tag: value for tag, value in badges if tag and value}


def priority(path=None):
    raw = load_profile(path).get("priority")
    return dict(raw) if isinstance(raw, dict) else {"source": {}, "people": []}


def channels_path(repo=None):
    explicit = os.environ.get("TRIAGE_CHANNELS")
    if explicit:
        return explicit
    config_file = os.path.join(CONFIG_DIR, "triage-channels.json")
    if os.path.isfile(config_file):
        return config_file
    base = os.environ.get("TRIAGE_HOME") or repo or "."
    return os.path.join(base, "triage-channels.json")
