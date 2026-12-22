#!/bin/bash
set -euo pipefail
d=$(cd "$(dirname "$0")" && pwd)
vm_host="${TRIAGE_VM_HOST:-triage}"
remote_host="${TRIAGE_REMOTE_HOST:-remote-host}"
put() {
  want=$(sha256sum < "$2" | cut -c1-64)
  scp -q "$2" "$1:.local/bin/wa-call.new"
  got=$(ssh "$1" 'chmod 755 ~/.local/bin/wa-call.new && mv ~/.local/bin/wa-call.new ~/.local/bin/wa-call && sha256sum < ~/.local/bin/wa-call' | cut -c1-64)
  [ "$got" = "$want" ] || { echo "$1: deployed wa-call does not match $2" >&2; exit 1; }
  echo "$1: wa-call $want"
}
put "$vm_host" "$d/wa-call"
put "$remote_host" "$d/wa-call-remote"
