#!/bin/sh
# Ротация копий deploy.sh: prune-backups.sh DIR keep-drills|drop-drills [KEEP...]
# deploy.sh передаёт этот файл в контейнер app через stdin (sh -s), DIR там — /data/backups. POSIX sh (busybox).
# Копия deploy.sh — DIR/<UTC ГГГГММДДTччммссZ>-<коммит>.db. Остаются 10 новых, самая ранняя копия каждого месяца
# (UTC) и названные в KEEP (полный путь или имя файла); у удалённой уходят и её -wal/-shm. drop-drills убирает
# остатки учений replica-drill-*.db*: deploy.sh просит это, только когда учение не идёт. Других файлов не трогает.
# Печатает одну строку JSON с итогом.
set -eu
export LC_ALL=C
[ $# -ge 2 ] || { echo 'Usage: prune-backups.sh DIR keep-drills|drop-drills [KEEP...]' >&2; exit 2; }
dir=$1 drills=$2
shift 2
case $drills in keep-drills | drop-drills) ;; *) echo "Unknown drills mode: $drills" >&2; exit 2 ;; esac
newest=10
pattern='[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]T[0-9][0-9][0-9][0-9][0-9][0-9]Z-*.db'
total=0 removed=0 drill_files=0
if [ -d "$dir" ]; then
  for f in "$dir"/$pattern; do
    if [ -f "$f" ]; then total=$((total + 1)); fi
  done
  # Имена начинаются с времени UTC: порядок раскрытия маски (LC_ALL=C) — от старых к новым.
  i=0 month=''
  for f in "$dir"/$pattern; do
    [ -f "$f" ] || continue
    i=$((i + 1))
    name=${f##*/}
    keep=false
    [ "$i" -le $((total - newest)) ] || keep=true
    first6=${name%"${name#??????}"}
    if [ "$first6" != "$month" ]; then month=$first6 keep=true; fi
    for k in "$@"; do
      [ -n "$k" ] || continue
      if [ "$f" = "$k" ] || [ "$name" = "${k##*/}" ]; then keep=true; fi
    done
    [ "$keep" = false ] || continue
    rm -f -- "$f" "$f-wal" "$f-shm"
    removed=$((removed + 1))
  done
  if [ "$drills" = drop-drills ]; then
    for f in "$dir"/replica-drill-*.db*; do
      [ -e "$f" ] || continue
      rm -f -- "$f"
      drill_files=$((drill_files + 1))
    done
  fi
fi
printf '{"ok":true,"backups":%s,"removed":%s,"drillFilesRemoved":%s}\n' "$total" "$removed" "$drill_files"
