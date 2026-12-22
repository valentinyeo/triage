import json
import os
import re
import time
from html import unescape
import urllib.error
import urllib.request

URL = "https://mcp.mail.superhuman.com/mcp"
CREDENTIALS = os.path.expanduser("~/.claude/.credentials.json")


class SuperhumanError(RuntimeError):
    pass


def plain(html, limit=1200):
    text = re.sub(r"(?is)<(style|script|head)[^>]*>.*?</\1>", " ", html or "")
    text = re.sub(r"(?is)<blockquote.*?</blockquote>|<div class=\"gmail_quote.*", " ", text)
    text = re.sub(r"(?i)<br\s*/?>|</(p|div|li)>", "\n", text)
    text = unescape(re.sub(r"<[^>]+>", " ", text))
    text = re.sub(r"(?m)^\s*On .{5,80} wrote:\s*$.*", " ", text, flags=re.S)
    return re.sub(r"[ \t\r\f\v]+", " ", re.sub(r"\n\s*\n+", "\n", text)).strip()[:limit]


def messages(thread, limit=1200):
    return [{"from": m.get("from"), "sent": (m.get("sent_at") or "")[:16], "text": plain(m.get("body") or m.get("snippet"), limit)}
            for m in thread.get("messages") or []]


def token():
    with open(CREDENTIALS) as handle:
        oauth = json.load(handle).get("mcpOAuth", {})
    entry = next((v for k, v in oauth.items() if k.startswith("superhuman|")), None)
    if not entry or not entry.get("accessToken"):
        raise SuperhumanError("no Superhuman login in Claude Code")
    expires = entry.get("expiresAt") or 0
    expires = expires / 1000 if expires > 1e12 else expires
    if expires and expires < time.time() + 60:
        raise SuperhumanError("Superhuman login expired; any Claude session using Superhuman renews it")
    return entry["accessToken"]


class Client:
    def __init__(self):
        self.auth = token()
        self.session = None
        self.counter = 0
        self.rpc("initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                                "clientInfo": {"name": "inbox-rank", "version": "1"}})
        self.post({"jsonrpc": "2.0", "method": "notifications/initialized"})

    def post(self, body):
        headers = {"Authorization": f"Bearer {self.auth}", "Content-Type": "application/json",
                   "Accept": "application/json, text/event-stream"}
        if self.session:
            headers["Mcp-Session-Id"] = self.session
        request = urllib.request.Request(URL, data=json.dumps(body).encode(), headers=headers, method="POST")
        try:
            with urllib.request.urlopen(request, timeout=120) as response:
                self.session = response.headers.get("Mcp-Session-Id") or self.session
                raw = response.read().decode()
                kind = response.headers.get("Content-Type", "")
        except urllib.error.HTTPError as error:
            raise SuperhumanError(f"HTTP {error.code}") from None
        if not raw.strip():
            return None
        if "text/event-stream" in kind:
            found = None
            for line in raw.splitlines():
                if line.startswith("data:"):
                    data = json.loads(line[5:].strip())
                    if data.get("id") == body.get("id"):
                        found = data
            return found
        return json.loads(raw)

    def rpc(self, method, params):
        self.counter += 1
        reply = self.post({"jsonrpc": "2.0", "id": self.counter, "method": method, "params": params})
        if not reply or "error" in reply:
            raise SuperhumanError(f"{method}: {(reply or {}).get('error', {}).get('message', 'no reply')}"[:200])
        return reply["result"]

    def tools(self):
        return [t["name"] for t in self.rpc("tools/list", {}).get("tools", [])]

    def call(self, name, args, tries=3):
        for attempt in range(tries):
            try:
                result = self.rpc("tools/call", {"name": name, "arguments": args})
            except SuperhumanError:
                if attempt == tries - 1:
                    raise
                time.sleep(2 * (attempt + 1))
                continue
            if result.get("isError"):
                if attempt == tries - 1:
                    raise SuperhumanError(f"{name} failed")
                time.sleep(2 * (attempt + 1))
                continue
            if result.get("structuredContent"):
                return result["structuredContent"]
            text = "".join(c.get("text", "") for c in result.get("content", []) if c.get("type") == "text")
            try:
                return json.loads(text)
            except ValueError:
                return {"text": text}
        raise SuperhumanError(f"{name} failed")

    def threads(self, account, labels, limit, start_date=None, pages=1):
        out, cursor = [], None
        for _ in range(pages):
            args = {"acting_email": account, "labels": labels, "limit": min(50, limit - len(out))}
            if start_date:
                args["start_date"] = start_date
            if cursor:
                args["cursor"] = cursor
            data = self.call("list_threads", args)
            out += data.get("threads") or data.get("items") or []
            cursor = data.get("next_cursor")
            if not cursor or len(out) >= limit:
                break
        return out

    def thread(self, account, thread_id, messages=4):
        return self.call("get_thread", {"acting_email": account, "thread_id": thread_id,
                                        "message_limit": messages, "include_comments": False})

    def archive(self, account, thread_id):
        thread = self.thread(account, thread_id, 1)
        if "INBOX" not in (thread.get("labels") or []):
            return {"archived": True, "already_archived": True}
        last = (thread.get("messages") or [{}])[-1]
        last_message_id = thread.get("last_message_id") or last.get("id") or last.get("message_id")
        if not last_message_id:
            raise SuperhumanError("missing last_message_id for archive")
        self.call("update_thread", {"acting_email": account, "thread_id": thread_id,
                                    "last_message_id": last_message_id, "mark_done": True})
        return {"archived": True, "already_archived": False}
