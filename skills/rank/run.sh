#!/usr/bin/env bash
set -uo pipefail
export PATH="$HOME/.local/bin:$HOME/.npm-global/bin:$PATH"
here="$(dirname "$(readlink -f "$0")")"
state="$HOME/.local/state/inbox-rank"
mkdir -p "$state"
exec 9>"$state/run.lock"
flock -n 9 || { echo "a run is already going" >&2; exit 0; }
out="$state/$(TZ=Europe/Berlin date +%F-%H%M%S)"
mkdir -p "$out"
limit="${RANK_LIMIT:-40}"
export TRIAGE_HOME="${TRIAGE_HOME:-$(dirname "$(dirname "$here")")}"
export JEV_LOG="$out/jev-cost.log"
cd "$HOME" || exit 1
echo "run folder $out" >&2

stem() {
  tr -c 'a-z0-9' '-' <<<"$1"
}

placeholder() {
  local file="$1" account="$2" reason="$3"
  [ -s "$file" ] && jq -e . "$file" >/dev/null 2>&1 && return 0
  jq -n --arg account "$account" --arg error "$reason" '{account: $account, error: $error, items: [], events: []}' >"$file"
}

due_for() {
  local account="$1" home="$2"
  HOME="$home" hypertask --json task list --assignee me --has-due-date 2>/dev/null |
    jq -c --arg account "$account" \
      '(if type == "array" then . elif type == "object" then ([.[] | arrays] | first // []) else [] end) | map(objects + {triage_account: $account})' \
      2>/dev/null || echo "hypertask due failed for $account" >&2
}

hypertask_due() {
  local profiles="${HYPERTASK_PROFILES_DIR:-$HOME/.config/triage-rank/hypertask-profiles}" dir
  {
    due_for hypertask "$HOME"
    for dir in "$profiles"/*/; do
      [ -f "$dir.hypertask/config.json" ] || continue
      due_for "$(basename "$dir")" "${dir%/}"
    done
  } | jq -s 'add // []' >"$out/hypertask-due.json" 2>/dev/null || echo '[]' >"$out/hypertask-due.json"
}

profile_accounts() {
  python3 -c 'import sys; sys.path.insert(0, sys.argv[1]); import profile; print("\n".join(profile.accounts()))' "$here"
}

profile_calendars() {
  python3 -c 'import sys; sys.path.insert(0, sys.argv[1]); import profile; print("\n".join(profile.calendars()))' "$here"
}

echo "stage collect" >&2
echo '{"labels":[],"archive":[]}' >"$out/labels.json"
python3 "$here/collect.py" "$out" >&2 || echo "collect exited non-zero" >&2
for name in slack whatsapp hypertask; do
  placeholder "$out/collected-$name.json" "$name" "collect crashed"
done

echo "stage judge" >&2
pids=()
for name in slack whatsapp hypertask; do
  python3 "$here/judge_main.py" messages "$name" "$out" & pids+=($!)
done
while read -r account; do
  [ -n "$account" ] || continue
  python3 "$here/judge_main.py" mail "$account" "$out/$(stem "$account").json" "$limit" & pids+=($!)
done < <(profile_accounts)
python3 "$here/judge_main.py" calendar "$out" & pids+=($!)
for pid in "${pids[@]}"; do
  wait "$pid" || echo "a judge exited non-zero" >&2
done
for name in slack whatsapp hypertask; do
  placeholder "$out/$name.json" "$name" "judge crashed"
done
while read -r account; do
  [ -n "$account" ] || continue
  placeholder "$out/$(stem "$account").json" "$account" "judge crashed"
done < <(profile_accounts)
while read -r account; do
  [ -n "$account" ] || continue
  placeholder "$out/calendar-$(stem "$account").json" "$account" "calendar crashed"
done < <(profile_calendars)

echo "stage combine" >&2
python3 "$here/combine.py" "$out" --top 0 | grep -E '^(total|error) ' >&2
if ! jq -e '(.items | length) > 0' "$out/ranked.json" >/dev/null 2>&1; then
  echo "run failed at combine: no threads ranked" >&2
  exit 1
fi

echo "stage prio" >&2
ff_key="$(yeo-key Fireflies FIREFLIES_API_KEY 2>/dev/null || true)"
if [ -n "$ff_key" ]; then
  FIREFLIES_API_KEY="$ff_key" python3 "$here/fireflies.py" "$out/fireflies.json" >&2 &
else
  echo '{"account":"fireflies","error":null,"items":[]}' >"$out/fireflies.json"
fi
python3 "$here/todos.py" "$out/todos.json" >&2 &
pecunia_url="$(python3 -c 'import sys; sys.path.insert(0, sys.argv[1]); import profile; print(profile.pecunia_url())' "$here" 2>/dev/null || true)"
pecunia_token="$(yeo-key "Pecunia Triage Token" PECUNIA_TRIAGE_TOKEN 2>/dev/null || true)"
if [ -n "$pecunia_url" ] && [ -n "$pecunia_token" ]; then
  pecunia_cf_id="$(yeo-key "Pecunia Access" CF_ACCESS_CLIENT_ID 2>/dev/null || yeo-key "Pecunia Access" username 2>/dev/null || true)"
  pecunia_cf_secret="$(yeo-key "Pecunia Access" CF_ACCESS_CLIENT_SECRET 2>/dev/null || yeo-key "Pecunia Access" credential 2>/dev/null || true)"
  PECUNIA_CASES_URL="$pecunia_url" PECUNIA_TRIAGE_TOKEN="$pecunia_token" PECUNIA_ACCESS_CLIENT_ID="$pecunia_cf_id" PECUNIA_ACCESS_CLIENT_SECRET="$pecunia_cf_secret" python3 "$here/pecunia.py" "$out/pecunia.json" >&2 &
else
  echo '{"account":"pecunia","error":null,"items":[]}' >"$out/pecunia.json"
fi
hypertask_due &
wait
placeholder "$out/fireflies.json" fireflies "fireflies crashed"
placeholder "$out/todos.json" todo "todos crashed"
placeholder "$out/pecunia.json" pecunia "pecunia crashed"
python3 "$here/prio_jev.py" "$out" || echo "prio_jev failed, topics use cached judgements only" >&2
python3 "$here/prio.py" merge "$out" >&2 || echo "prio merge failed, sending items without topics" >&2
python3 "$here/summarize.py" "$out" >&2 || echo "summarize failed, ingesting without summaries" >&2

echo "stage ingest" >&2
python3 "$here/ingest_triage_web.py" "$out" || { echo "run failed at ingest" >&2; exit 1; }
echo "run finished clean" >&2
