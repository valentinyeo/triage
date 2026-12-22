import json
import os
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

TRIGGER_KINDS = {"msg", "message"}
DEBOUNCE = 5.0
COOLDOWN = 60.0
BACKOFF_START = 1.0
BACKOFF_MAX = 120.0
READ_TIMEOUT = 90
UNIT = "triage-jev-rank.service"


def log(text):
    print(time.strftime("%H:%M:%S ") + text, file=sys.stderr, flush=True)


class Trigger:
    def __init__(self, start=None, clock=time.monotonic):
        self.start = start or self.start_unit
        self.clock = clock
        self.lock = threading.Lock()
        self.timer = None
        self.last = None

    def start_unit(self):
        done = subprocess.run(["systemctl", "--user", "start", "--no-block", UNIT], capture_output=True, text=True)
        if done.returncode != 0:
            log(f"could not start {UNIT}: exit {done.returncode}")

    def poke(self):
        with self.lock:
            if self.timer is not None:
                self.timer.cancel()
            self.timer = threading.Timer(DEBOUNCE, self.fire)
            self.timer.daemon = True
            self.timer.start()

    def fire(self):
        with self.lock:
            self.timer = None
            now = self.clock()
            if self.last is not None and now - self.last < COOLDOWN:
                wait = COOLDOWN - (now - self.last)
                self.timer = threading.Timer(wait, self.fire)
                self.timer.daemon = True
                self.timer.start()
                return
            self.last = now
        log(f"new message, starting {UNIT}")
        self.start()


def wanted(data):
    try:
        event = json.loads(data)
    except ValueError:
        return False
    return isinstance(event, dict) and event.get("kind") in TRIGGER_KINDS


def events(response):
    data, event_id = [], None
    for raw in response:
        line = raw.decode("utf-8", errors="replace").rstrip("\r\n")
        if not line:
            if data:
                yield event_id, "\n".join(data)
            data = []
            continue
        if line.startswith(":"):
            continue
        field, _, value = line.partition(":")
        value = value[1:] if value.startswith(" ") else value
        if field == "data":
            data.append(value)
        elif field == "id":
            event_id = value


def watch(url, token, trigger):
    last_id, backoff = None, BACKOFF_START
    while True:
        headers = {"Authorization": f"Bearer {token}", "Accept": "text/event-stream", "User-Agent": "triage-rank/1"}
        if last_id:
            headers["Last-Event-ID"] = last_id
        try:
            with urllib.request.urlopen(urllib.request.Request(url, headers=headers), timeout=READ_TIMEOUT) as response:
                log("connected")
                backoff = BACKOFF_START
                for event_id, data in events(response):
                    last_id = event_id or last_id
                    if wanted(data):
                        trigger.poke()
            log("stream ended")
        except urllib.error.HTTPError as error:
            log(f"HTTP {error.code}")
        except (urllib.error.URLError, OSError, TimeoutError) as error:
            log(f"disconnected: {type(error).__name__}")
        time.sleep(backoff)
        backoff = min(BACKOFF_MAX, backoff * 2)


def main():
    base = os.environ.get("WAZIG_HUB_URL", "").rstrip("/")
    token = os.environ.get("WAZIG_HUB_TOKEN", "")
    if not base or not token:
        sys.exit("WAZIG_HUB_URL and WAZIG_HUB_TOKEN must be set")
    watch(base + "/v1/wazig/events", token, Trigger())


if __name__ == "__main__":
    main()
