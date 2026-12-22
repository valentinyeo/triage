import datetime
import re
from zoneinfo import ZoneInfo

PREFIX = re.compile(
    r"^\s*(?:"
    r"Invitation|"
    r"Updated invitation(?: with note)?|"
    r"(?:Canceled|Cancelled) event(?: with note)?|"
    r"Accepted|Declined|Tentative"
    r"):",
    re.I,
)
RECURRING = re.compile(r"\b(?:weekly|daily|monthly|yearly)\b|\bevery\s+|\bfrom\b.+\bto\b.+\bon\b", re.I)
MONTH_PATTERN = r"(?:Jan(?:uary)?|Feb(?:ruary)?|Mar(?:ch)?|Apr(?:il)?|May|Jun(?:e)?|Jul(?:y)?|Aug(?:ust)?|Sep(?:t(?:ember)?)?|Oct(?:ober)?|Nov(?:ember)?|Dec(?:ember)?)"
WEEKDAY_PATTERN = r"(?:(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)[a-z]*\s+)?"
DATE_TOKEN = rf"{WEEKDAY_PATTERN}{MONTH_PATTERN}\s+\d{{1,2}},?\s+\d{{4}}"
PART_RE = re.compile(rf"^\s*({DATE_TOKEN})\s*(.*)$", re.I)
DATE_RE = re.compile(rf"^\s*{WEEKDAY_PATTERN}({MONTH_PATTERN})\s+(\d{{1,2}}),?\s+(\d{{4}})\s*$", re.I)
TIME_12 = re.compile(r"^(\d{1,2})(?::(\d{2}))?\s*(am|pm)$", re.I)
TIME_24 = re.compile(r"^(\d{1,2}):(\d{2})$")
TRAILING_GROUP = re.compile(r"\s*\(([^()]*)\)\s*$")
OFFSET_RE = re.compile(r"^(?:GMT|UTC)([+-])(\d{1,2})(?::?(\d{2}))?$", re.I)
MONTHS = {
    "jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
    "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}
OFFSETS = {
    "UTC": 0, "GMT": 0, "WET": 0, "WEST": 60, "BST": 60, "CET": 60, "CEST": 120,
    "EET": 120, "EEST": 180, "EST": -300, "EDT": -240, "CST": -360, "CDT": -300,
    "MST": -420, "MDT": -360, "PST": -480, "PDT": -420, "IST": 330, "JST": 540,
    "AEST": 600, "AEDT": 660,
}
BERLIN = ZoneInfo("Europe/Berlin")


def is_invitation(subject):
    return bool(PREFIX.match(str(subject or "")))


def resolve_timezone(name):
    cleaned = str(name or "").strip()
    if not cleaned:
        return None
    key = cleaned.upper()
    if key in OFFSETS:
        return datetime.timezone(datetime.timedelta(minutes=OFFSETS[key]))
    offset = OFFSET_RE.match(cleaned)
    if offset:
        sign = 1 if offset.group(1) == "+" else -1
        hours = int(offset.group(2))
        minutes = int(offset.group(3) or 0)
        if hours > 14 or minutes >= 60:
            return None
        return datetime.timezone(sign * datetime.timedelta(hours=hours, minutes=minutes))
    try:
        return ZoneInfo(cleaned)
    except Exception:
        return None


def parse_date(text):
    match = DATE_RE.match(text)
    if not match:
        return None
    month = MONTHS[match.group(1)[:3].lower()]
    try:
        return datetime.date(int(match.group(3)), month, int(match.group(2)))
    except ValueError:
        return None


def parse_time(text):
    match = TIME_12.match(text.strip())
    if match:
        hour = int(match.group(1))
        minute = int(match.group(2) or 0)
        meridiem = match.group(3).lower()
        if hour < 1 or hour > 12 or minute >= 60:
            return None
        if meridiem == "am":
            hour = 0 if hour == 12 else hour
        else:
            hour = 12 if hour == 12 else hour + 12
        return hour, minute
    match = TIME_24.match(text.strip())
    if match:
        hour = int(match.group(1))
        minute = int(match.group(2))
        if hour > 23 or minute >= 60:
            return None
        return hour, minute
    return None


def split_part(text):
    match = PART_RE.match(text)
    if not match:
        return None
    day = parse_date(match.group(1))
    if day is None:
        return None
    rest = match.group(2).strip()
    if not rest:
        return day, None
    time = parse_time(rest)
    if time is None:
        return None
    return day, time


def choose_timezone(groups, has_time):
    if not groups:
        return True, None
    candidate = resolve_timezone(groups[-1])
    if candidate is not None:
        return True, candidate
    if len(groups) >= 2:
        candidate = resolve_timezone(groups[0])
        if candidate is not None:
            return True, candidate
        return False, None
    if not has_time:
        return True, None
    return False, None


def parse_invitation_end(subject):
    text = str(subject or "")
    if not is_invitation(text) or " @ " not in text:
        return None
    segment = text.rsplit(" @ ", 1)[1].strip()
    if RECURRING.search(segment):
        return None
    groups = []
    core = segment
    while True:
        match = TRAILING_GROUP.search(core)
        if not match:
            break
        groups.insert(0, match.group(1).strip())
        core = core[:match.start()].strip()
    parts = [part.strip() for part in re.split(r"\s*[-\u2013]\s*", core) if part.strip()]
    if not parts or len(parts) > 2:
        return None
    parsed = []
    for part in parts:
        item = split_part(part)
        if item is not None:
            parsed.append((item, True))
            continue
        if parsed and parsed[0][0][1] is not None:
            time = parse_time(part)
            if time is None:
                return None
            parsed.append(((parsed[0][0][0], time), False))
            continue
        return None
    has_time = any(item[0][1] is not None for item in parsed)
    ok, tz = choose_timezone(groups, has_time)
    if not ok:
        return None
    day1, time1 = parsed[0][0]
    if len(parsed) == 1:
        if time1 is None:
            return datetime.datetime(day1.year, day1.month, day1.day, 23, 59, 59, tzinfo=BERLIN)
        if tz is None:
            return None
        start = datetime.datetime(day1.year, day1.month, day1.day, time1[0], time1[1], tzinfo=tz)
        return start + datetime.timedelta(hours=1)
    second, second_explicit = parsed[1]
    day2, time2 = second
    if time1 is None and time2 is None:
        return datetime.datetime(day2.year, day2.month, day2.day, 23, 59, 59, tzinfo=BERLIN)
    if time1 is None or time2 is None or tz is None:
        return None
    start = datetime.datetime(day1.year, day1.month, day1.day, time1[0], time1[1], tzinfo=tz)
    end = datetime.datetime(day2.year, day2.month, day2.day, time2[0], time2[1], tzinfo=tz)
    if not second_explicit and end < start:
        end += datetime.timedelta(days=1)
    return end


def is_past_invitation(subject, now=None, message_count=1):
    if message_count is not None and int(message_count) > 1:
        return False
    end = parse_invitation_end(subject)
    if end is None:
        return False
    ref = now or datetime.datetime.now(datetime.timezone.utc)
    if ref.tzinfo is None:
        ref = ref.replace(tzinfo=datetime.timezone.utc)
    return end < ref
