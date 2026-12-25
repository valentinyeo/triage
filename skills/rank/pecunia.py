import json
import os
import sys
import urllib.parse
import urllib.request

import profile

TIMEOUT = 20
URGENCIES = ("now", "soon", "fyi")


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


OPENER = urllib.request.build_opener(NoRedirect)


def setting(name):
    return os.environ.get(name, "").strip()


def cases_url():
    return setting("PECUNIA_CASES_URL") or profile.pecunia_url()


def headers(token, client_id="", client_secret=""):
    out = {"Authorization": f"Bearer {token}", "User-Agent": "triage-rank/1", "Accept": "application/json"}
    if client_id and client_secret:
        out.update({"CF-Access-Client-Id": client_id, "CF-Access-Client-Secret": client_secret})
    return out


def env_headers():
    return headers(setting("PECUNIA_TRIAGE_TOKEN"), setting("PECUNIA_ACCESS_CLIENT_ID"), setting("PECUNIA_ACCESS_CLIENT_SECRET"))


def fetch(url):
    request = urllib.request.Request(url, headers=env_headers())
    with OPENER.open(request, timeout=TIMEOUT) as response:
        data = json.loads(response.read().decode())
    if not isinstance(data, dict) or not isinstance(data.get("items"), list):
        raise ValueError("response has no items list")
    return data["items"]


def text(value):
    return str(value or "").strip()


def normalize(raw):
    if not isinstance(raw, dict) or not text(raw.get("id")) or not text(raw.get("title")):
        return None
    urgency = raw.get("urgency") if raw.get("urgency") in URGENCIES else "soon"
    sender, at, body = text(raw.get("account")) or "Pecunia", text(raw.get("occurred_at")), text(raw.get("body"))
    return {
        "source": "case",
        "account": "pecunia",
        "thread_id": text(raw["id"]),
        "subject": text(raw["title"]),
        "from": sender,
        "last_message_at": at,
        "text": body,
        "full": [{"f": sender, "t": at, "x": body}],
        "url": text(raw.get("url")) or None,
        "due": text(raw.get("due"))[:10] or None,
        "tag": text(raw.get("tag")) or "Finance",
        "urgency": urgency,
        "why": "money or deadline" if raw.get("due") or urgency == "now" else "finance alert",
        "noise": 0.0,
    }


def collect():
    url = cases_url()
    if not url or not setting("PECUNIA_TRIAGE_TOKEN"):
        return []
    return [row for row in map(normalize, fetch(url)) if row]


def dismiss(case_id, url=None, token=None, client_id=None, client_secret=None):
    base = (url or cases_url()).rstrip("/")
    auth = headers(token or setting("PECUNIA_TRIAGE_TOKEN"), client_id or setting("PECUNIA_ACCESS_CLIENT_ID"),
                   client_secret or setting("PECUNIA_ACCESS_CLIENT_SECRET"))
    target = f"{base}/{urllib.parse.quote(str(case_id), safe='')}/dismiss"
    with OPENER.open(urllib.request.Request(target, data=b"", method="POST", headers=auth), timeout=TIMEOUT) as response:
        return response.status


def write(path, result):
    tmp = f"{path}.{os.getpid()}.tmp"
    with open(tmp, "w") as handle:
        json.dump(result, handle, ensure_ascii=False, indent=1)
    os.replace(tmp, path)


def main():
    try:
        result = {"account": "pecunia", "error": None, "items": collect()}
    except Exception as error:
        result = {"account": "pecunia", "error": str(error)[:160] or type(error).__name__, "items": []}
        print(f"pecunia error {result['error']}", file=sys.stderr)
    write(sys.argv[1], result)
    print(f"pecunia {len(result['items'])} cases")


if __name__ == "__main__":
    main()
