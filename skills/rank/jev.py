import hashlib
import json
import os
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor

MODEL = "typesafe/jev-1.14"
BASE = "https://openrouter.ai/api/alpha"
KEY_ITEM = "Jev for Triage Openrouter"
WORKERS = 8
TRIES = 5
LOG = os.environ.get("JEV_LOG")
CACHE = os.environ.get("JEV_CACHE", os.path.expanduser("~/.local/state/inbox-rank/jev-cache.json"))
CACHE_DAYS = 2

_key = None
_lock = threading.Lock()
spent = {"cost": 0.0, "calls": 0, "model": None}


class JevError(RuntimeError):
    pass


def key():
    global _key
    if _key is None:
        bin_dir = os.path.expanduser("~/.local/bin")
        done = subprocess.run([os.path.join(bin_dir, "yeo-key"), KEY_ITEM, "credential"], capture_output=True, text=True)
        if done.returncode != 0 or not done.stdout.strip():
            raise JevError("Jev key not readable from 1Password item " + KEY_ITEM)
        _key = done.stdout.strip()
    return _key


def post(path, body):
    request = urllib.request.Request(BASE + path, data=json.dumps(body).encode(), method="POST",
                                     headers={"Authorization": f"Bearer {key()}", "Content-Type": "application/json"})
    for attempt in range(TRIES):
        try:
            with urllib.request.urlopen(request, timeout=120) as response:
                data = json.loads(response.read().decode())
        except urllib.error.HTTPError as error:
            text = error.read().decode(errors="replace")
            retry = error.code == 429 or error.code >= 500 or (error.code == 402 and "openrouter_in_flight_budget" in text)
            if not retry or attempt == TRIES - 1:
                raise JevError(f"Jev HTTP {error.code}: {text[:300]}") from None
            wait = error.headers.get("Retry-After")
            time.sleep(float(wait) if wait and wait.replace(".", "", 1).isdigit() else 2 ** attempt)
            continue
        except (urllib.error.URLError, TimeoutError) as error:
            if attempt == TRIES - 1:
                raise JevError(f"Jev unreachable: {error}") from None
            time.sleep(2 ** attempt)
            continue
        with _lock:
            spent["cost"] += float((data.get("usage") or {}).get("cost") or 0)
            spent["calls"] += 1
            spent["model"] = data.get("model") or spent["model"]
        return data
    raise JevError("Jev gave no answer")


def as_api(questions):
    out = {}
    for name, q in questions.items():
        text = q.get("instructions", "")
        if q["type"] == "noul":
            if isinstance(q.get("criteria"), str):
                text = f"{text} {q['criteria']}".strip()
            out[name] = {"type": "noul", "instructions": text}
            if isinstance(q.get("criteria"), dict):
                out[name]["criteria"] = q["criteria"]
        elif q["type"] == "choice":
            criteria = q.get("criteria")
            if not isinstance(criteria, dict):
                if isinstance(criteria, str):
                    text = f"{text} {criteria}".strip()
                criteria = {option: option.replace("_", " ") for option in q["options"]}
            out[name] = {"type": "choice", "instructions": text, "criteria": criteria}
        elif q["type"] == "score":
            if isinstance(q.get("criteria"), str):
                text = f"{text} {q['criteria']}".strip()
            scale = q.get("scale") or q.get("criteria")
            out[name] = {"type": "score", "instructions": text, "criteria": [s.replace("_", " ") for s in scale]}
    return out


def as_answers(answers):
    out = {}
    for name, a in answers.items():
        if a.get("type") == "noul":
            out[name] = {"p": round(float(a.get("noul") or 0), 3)}
        elif a.get("type") == "choice":
            out[name] = {"value": a.get("choice"), "probs": {k: round(float(v), 3) for k, v in (a.get("probabilities") or {}).items()}}
        elif a.get("type") == "score":
            probs = a.get("probabilities") or {}
            out[name] = {"value": a.get("score"), "probs": [round(float(probs.get(str(n), 0)), 3) for n in range(len(probs))]}
    return out


def decide(state, questions):
    data = post("/decisions", {"model": MODEL, "state": state, "questions": as_api(questions)})
    return as_answers(data.get("answers") or {})


def extract(state, fields):
    text = state if isinstance(state, str) else json.dumps(state, ensure_ascii=False)
    data = post("/extractions", {"model": MODEL, "state": text, "fields": fields})
    return data.get("fields") or data.get("answers") or data


def load_cache():
    try:
        with open(CACHE) as handle:
            data = json.load(handle)
    except (OSError, ValueError):
        return {}
    cutoff = time.time() - CACHE_DAYS * 86400
    return {k: v for k, v in data.items() if v.get("at", 0) >= cutoff}


def save_cache(new):
    if not new:
        return
    os.makedirs(os.path.dirname(CACHE), exist_ok=True)
    data = dict(load_cache(), **new)
    tmp = f"{CACHE}.{os.getpid()}.{threading.get_ident()}.tmp"
    with open(tmp, "w") as handle:
        json.dump(data, handle, ensure_ascii=False)
    os.replace(tmp, CACHE)


def cache_key(state, questions):
    raw = json.dumps([MODEL, state, as_api(questions)], ensure_ascii=False, sort_keys=True)
    return hashlib.sha256(raw.encode()).hexdigest()


def decide_all(states, questions):
    cache = load_cache()
    keys = [cache_key(s, questions) for s in states]
    hits = sum(1 for k in keys if k in cache)

    def one(pair):
        state, k = pair
        if k in cache:
            return cache[k]["a"]
        try:
            return decide(state, questions)
        except JevError as error:
            return {"error": str(error)[:200]}
    with ThreadPoolExecutor(WORKERS) as pool:
        answers = list(pool.map(one, zip(states, keys)))
    now = time.time()
    save_cache({k: {"at": now, "a": a} for k, a in zip(keys, answers) if "error" not in a and k not in cache})
    spent["cached"] = spent.get("cached", 0) + hits
    failed = [a["error"] for a in answers if "error" in a]
    spent["errors"] = spent.get("errors", 0) + len(failed)
    if failed:
        spent["last_error"] = failed[-1][:120].replace("$", "USD ")
    return answers


def report(label):
    line = f"jev {label}: {spent['calls']} calls, {spent.get('cached', 0)} cached, {spent.get('errors', 0)} errors, ${spent['cost']:.5f}, {spent['model']}"
    if spent.get("last_error"):
        line += f", last error: {spent['last_error']}"
    print(line, file=sys.stderr)
    if LOG:
        with open(LOG, "a") as handle:
            handle.write(line + "\n")
