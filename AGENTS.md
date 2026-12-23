# ledger

Финансовая база агентства: журнал двойной записи, сбор Bybit и карт, начисления и долги людям, ночные брифы владельцу,
SQL для агентов. Go, SQLite с Litestream, прод на `agency-de`. Люди, смены, отчёты и «чья продажа» живут в хабе,
ledger забирает их сам.

## Запуск

- Сервис: `LEDGER_DB=./var/dev.db LEDGER_SCHEDULER=off LEDGER_ADDR=127.0.0.1:8080 go run ./cmd/ledger serve`,
  проверка: `go run ./cmd/ledger probe --url http://127.0.0.1:8080/health --print`.
- Ключ: `LEDGER_DB=./var/dev.db go run ./cmd/ledger keys create dev --scope read`. Запрос:
  `LEDGER_URL=http://127.0.0.1:8080 LEDGER_KEY=<ключ> go run ./cmd/ledger sql "SELECT * FROM v_balances"`.
- Все команды: `ledger help`. Таблицы и колонки с описаниями: `ledger schema [таблица]`.
- Перед PR: `gofmt -l .`, `go vet ./...`, `go test` затронутых пакетов.

## Увидеть изменение

Экранов здесь нет: результат виден в CLI, а в Workboard «Деньги» его показывает хаб. На настоящих данных:
`cp ~/Backups/ledger/<последняя>/ledger.db ./var/dev.db`, поднять сервис с `LEDGER_SCHEDULER=off` и сравнить команду до
и после правки. Прод читать свободно: `~/.config/ledger/bin/ledger sql "…"`, `… health`, `… payables`.

## Выкатка

`bash deploy/release.sh` с мака после зелёного main, только план: `--plan`. Проверка:
`curl https://ledger.gosling-agency.ru/health`, поле `build`. Откат, копии, восстановление, ключи, задания мака и рутины
OpenClaw: `deploy/README.md`. Команды «рядом с базой» на проде:
`ssh root@152.53.191.242 'cd /opt/ledger && bash deploy/compose.sh exec -T app ledger …'`.

## Опасно

- Репозиторий публичный. Настоящих имён, сумм, ставок, контрагентов и адресов кошельков нет нигде: ни в коде, ни в
  тестах, ни в документах, ни в PR. Только синтетика.
- ledger считает деньги и никогда их не двигает, людям не пишет.
- Проводки не правятся и не удаляются: исправление — сторно и новая проводка через спор (`ledger dispute`).
- Выключатели начислений (`ledger payroll …-from`, `ledger decision hub-from`) и решения по выплаченным дням меняют
  выплаты: только по слову владельца.
- Ключи лежат в `/etc/ledger/ledger.env` на сервере и в `~/.config/ledger/` на маке. Не печатать.

## Грабли

- Фича — свой файл в `internal/cli` (`cli.Command` в `init`), маршруты — `server.Register`, джобы — `server.Every`,
  права — `auth.Require`.
- Миграции `internal/db/migrations/NNNN_*.sql` только вперёд. Новая таблица или колонка получает русское описание в
  `schema_docs` той же миграцией: агенты пишут SQL по `ledger schema`.
- У продажи две ссылки: id хаба и ссылка площадки. «Та же ли это продажа» спрашивать только через
  `internal/hub/salerefs.go`, в SQL — через `hub_transactions`.
- `internal/payroll/parse.go` повторяет Python до бита: суммы через `pySum`, произведение в `float64(x*y)` перед
  сложением. Эталон — `internal/payroll/testdata/golden.json`, генератор рядом.
- Драйвер modernc прерывает запрос по контексту только на первом шаге, поэтому таймаут SQL агентов держит свой сторож.
  После обновления драйвера — `go test ./internal/agentsql`.

## Где что описано

- `docs/reference/accruals.md` — из чего складывается начисление, выключатели, выплаченные дни, общаки, вычеты, выплата.
- `docs/reference/hub.md` — джобы лент хаба, придержанное, две ссылки продажи.
- `docs/reference/api.md` — права ключей, ключи агентов хаба, маршруты для хаба.
- `docs/reference/money.md` — Bybit, монеты, карты, бриф и решения, параметры владельца.
- `docs/runbooks/hub-restore.md` — что сделать, если хаб восстановлен из копии.
- `docs/specs/2026-11-04-ledger-design.md` — ТЗ, планы — `docs/plans/`.
