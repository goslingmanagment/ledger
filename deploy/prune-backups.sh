#!/bin/sh
# Ротация копий deploy.sh: prune-backups.sh DIR keep-drills|drop-drills [KEEP...]
# deploy.sh передаёт этот файл в контейнер app через stdin (sh -s), DIR там — /data/backups. POSIX sh (busybox).
# Копия deploy.sh — ровно DIR/<UTC ГГГГММДДTччммссZ>-<12 строчных hex коммита>.db (deploy.sh: ${target:0:12}).
# Ручные копии с любым другим именем (before-manual-repair и т. п.) ротация не видит: не считает, не удаляет
# и не делает «последней в месяце». Остаются 10 новых, последняя копия каждого месяца (UTC) и названные в KEEP
# (полный путь или имя файла); у удалённой уходят и её -wal/-shm. drop-drills убирает только остатки учений
# replica-drill-<UTC>.db (.db, -wal, -shm, .tmp — имя replica-drill.sh): deploy.sh просит это, только когда
# учение не идёт. Других файлов не трогает.
# Печатает одну строку JSON с итогом.
set -eu
export LC_ALL=C
[ $# -ge 2 ] || { echo 'Usage: prune-backups.sh DIR keep-drills|drop-drills [KEEP...]' >&2; exit 2; }
dir=$1 drills=$2
shift 2
case $drills in keep-drills | drop-drills) ;; *) echo "Unknown drills mode: $drills" >&2; exit 2 ;; esac
newest=10
utc='[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]T[0-9][0-9][0-9][0-9][0-9][0-9]Z'
hex='[0-9a-f]'
pattern="$utc-$hex$hex$hex$hex$hex$hex$hex$hex$hex$hex$hex$hex.db"
total=0 removed=0 drill_files=0

maybe_remove() {
  cand=$1 cand_idx=$2 is_month_last=$3
  shift 3
  cname=${cand##*/}
  keep=false
  [ "$cand_idx" -le $((total - newest)) ] || keep=true
  [ "$is_month_last" = false ] || keep=true
  for k in "$@"; do
    [ -n "$k" ] || continue
    if [ "$cand" = "$k" ] || [ "$cname" = "${k##*/}" ]; then keep=true; fi
  done
  [ "$keep" = false ] || return 0
  rm -f -- "$cand" "$cand-wal" "$cand-shm"
  removed=$((removed + 1))
}

if [ -d "$dir" ]; then
  for f in "$dir"/$pattern; do
    if [ -f "$f" ]; then total=$((total + 1)); fi
  done
  # Имена начинаются с времени UTC: порядок раскрытия маски (LC_ALL=C) — от старых к новым.
  # Сдвигаем оценку на один шаг, чтобы знать, является ли предыдущий файл последним в своём месяце.
  i=0 prev='' prev_i=0 prev_month=''
  for f in "$dir"/$pattern; do
    [ -f "$f" ] || continue
    i=$((i + 1))
    name=${f##*/}
    first6=${name%"${name#??????}"}
    if [ -n "$prev" ]; then
      if [ "$first6" != "$prev_month" ]; then
        maybe_remove "$prev" "$prev_i" true "$@"
      else
        maybe_remove "$prev" "$prev_i" false "$@"
      fi
    fi
    prev=$f prev_i=$i prev_month=$first6
  done
  if [ -n "$prev" ]; then
    maybe_remove "$prev" "$prev_i" true "$@"
  fi
  if [ "$drills" = drop-drills ]; then
    for f in "$dir"/replica-drill-$utc.db "$dir"/replica-drill-$utc.db-wal "$dir"/replica-drill-$utc.db-shm "$dir"/replica-drill-$utc.db.tmp; do
      [ -f "$f" ] || [ -L "$f" ] || continue
      rm -f -- "$f"
      drill_files=$((drill_files + 1))
    done
  fi
fi
printf '{"ok":true,"backups":%s,"removed":%s,"drillFilesRemoved":%s}\n' "$total" "$removed" "$drill_files"
