#!/usr/bin/env bash
# Учение на VPS: восстановить базу из реплики Litestream во временный файл и проверить его.
#   cd /opt/ledger && set -a && . /etc/ledger/ledger.env && set +a && bash deploy/replica-drill.sh
set -Eeuo pipefail
repo=$(git rev-parse --show-toplevel)
cd "$repo"
source "$repo/deploy/common.sh"
load_current_release
drill_lock="$(replica_drill_lock_file)"
if command -v flock >/dev/null 2>&1 && mkdir -p "$(dirname "$drill_lock")" 2>/dev/null; then
  exec 8>"$drill_lock"
  flock 8
fi
out="/data/backups/replica-drill-$(date -u +%Y%m%dT%H%M%SZ).db"
trap 'dc exec -T app rm -f "$out" "$out-wal" "$out-shm" >/dev/null 2>&1 || true' EXIT
dc exec -T app mkdir -p /data/backups
dc exec -T litestream litestream restore -config /etc/litestream.yml -o "$out" /data/ledger.db
result=$(dc exec -T app ledger verify "$out")
dc exec -T app rm -f "$out" "$out-wal" "$out-shm"
jq -n --argjson verify "$result" '{ok:true,replicaRestore:$verify}'
