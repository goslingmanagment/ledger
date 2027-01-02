#!/usr/bin/env python3
"""Отмечает ночной бриф отправленным по квитанции OpenClaw: только то, что точно дошло до владельца.
Сообщение уходит после хода агента, поэтому сам агент этого знать не может. Запускает условие утреннего health.
Отметка влияет на счёт «висит» и на то, какие строки «записал сам» уже показаны: без квитанции они придут снова."""
import json
import os
import re
import sqlite3
import subprocess
import sys
from contextlib import closing

DECLARATION = "ledger-nightly:v1"
# Первая строка сообщения или короткое резюме record_result («Бриф #N: …»).
TITLE = re.compile(r"(?:💰\s*)?(?:Байбит\s*[·:—-]\s*)?бриф\s*#([1-9][0-9]*)(?:\s*:.*)?", re.I)
POSITIVE_ID = re.compile(r"[1-9][0-9]*")
LEDGER = os.path.expanduser("~/.config/ledger/bin/ledger")
STATE_DB = os.path.expanduser("~/.openclaw/state/openclaw.sqlite")


def query(sql, *args):
    """Базу шлюза читаем сами: команда `openclaw` на сервере запускается 5 секунд, а на всё условие шлюз даёт 30."""
    with closing(sqlite3.connect(f"file:{STATE_DB}?mode=ro", uri=True, timeout=10)) as db:
        return [json.loads(row[0] or "{}") for row in db.execute(sql, args)]


def destination(data):
    if not isinstance(data, dict) or data.get("channel") != "telegram" or data.get("accountId") != "chat":
        return None
    address = str(data.get("to", "")).removeprefix("telegram:")
    return address if POSITIVE_ID.fullmatch(address) else None


def delivered_brief(entry, target):
    if not (target and isinstance(entry, dict) and entry.get("kind") == "cron-run"
            and entry.get("status") == "ok" and entry.get("delivered") is True
            and entry.get("deliveryStatus") == "delivered"):
        return None
    delivery = entry.get("delivery")
    if not isinstance(delivery, dict):
        return None
    resolved, receipts = delivery.get("resolved"), delivery.get("receipts")
    if destination(resolved) != target or resolved.get("ok") is not True:
        return None
    # У длинного сообщения может быть несколько частей. Все они должны дойти в ту же личку.
    if not isinstance(receipts, list) or not receipts or not all(
        destination(r) == target and r.get("ok", True) is True and not r.get("error")
        and POSITIVE_ID.fullmatch(str(r.get("messageId", ""))) for r in receipts
    ):
        return None
    summary = entry.get("summary")
    if not isinstance(summary, str) or not summary.strip():
        return None
    match = TITLE.fullmatch(summary.strip().splitlines()[0].strip("*# "))
    return match[1] if match else None


def main():
    matches = query("select job_json from cron_jobs where declaration_key = ?", DECLARATION)
    if len(matches) != 1:
        return
    job = matches[0]
    delivery = job.get("delivery")
    target = destination(delivery)
    if not target or delivery.get("mode") != "announce":
        return
    entries = query("select detail_json from task_runs where runtime = 'cron' and source_id = ? "
                    "order by coalesce(ended_at, last_event_at, created_at) desc limit 20", job["id"])
    seen = set()
    for e in entries:
        number = delivered_brief(e, target)
        if number and number not in seen:
            subprocess.run([LEDGER, "brief-sent", "--brief", number], check=True, stdout=subprocess.DEVNULL)
            seen.add(number)


if __name__ == "__main__":
    try:
        main()
    except (subprocess.SubprocessError, sqlite3.Error, OSError, ValueError) as err:
        sys.exit(f"квитанции брифа не прочитаны: {err}")
