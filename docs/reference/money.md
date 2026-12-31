# Bybit, карты, бриф, параметры

Код: `internal/bybit`, `internal/cards`, `internal/brief`, `internal/journal`, `internal/hub/settings.go`.

## Режим

`settings.mode`: `live` — ledger ведёт журнал, `shadow` — только предлагает, канон снаружи (`ledger mode`). Прод в `live`:
зеркало журнала пишет `ledger mirror`, импорт из файла закрыт.

## Bybit

Джоб `bybit` раз в 15 минут, `bybit-balance` раз в час. Локально: `LEDGER_BYBIT_API_KEY=… LEDGER_BYBIT_API_SECRET=…
ledger bybit fetch --since ГГГГ-ММ-ДД`; с `--since` водяные знаки не двигаются. Прогон и Funding — `ledger bybit status`,
движения без строки журнала — `ledger bybit unlinked`, связать вручную — `ledger bybit link`.

**Монеты.** Счёт `bybit:btc` держит монету по средней цене покупки (`internal/bybit/coincost.go`). С настройки
`coin_cost_from` каждый платёж монетой выравнивает счёт, разница уходит в `income:other`. Посмотреть —
`ledger bybit coin-cost`, включить — `--from ГГГГ-ММ-ДД --apply` рядом с базой. Метод в журнале — `SOL (Bybit)[ → …]`,
иной — ошибка. Монета без строк Funding заводится строкой `transfer`, «Остаток на старте», «Кому/Откуда» `SOL (Bybit)`:
счёт откроется сам.

## Карты

`ledger collect cards` на маке читает бота через `tg history`, сервер разбирает события при приходе и раз в 15 минут.
Загрузка с даты `settings.cards_load_from` (без настройки 2026-09-05) — проводка кошелёк → карта. Бот так же печатает
зачисление саппорта и перенос между картами: ответ владельца без строки из кошелька сторнирует загрузку.
`ledger cards balances` — журнал против остатков бота, `ledger cards link <msg_id> <withdrawal:N>` — депозит с выводом,
`ledger cards anchor` — остаток со скрина.

## Бриф и решения

`ledger brief` повторяет открытый неотправленный бриф или собирает новый из открытых предложений. Номера пунктов заморожены.
Если более новые доставленные брифы уже показали все ещё актуальные пункты черновика в тех же версиях, он
остаётся в истории без отметки отправки и больше не предлагается для повтора или в `ledger pending`.
`ledger brief-sent --brief N` отмечает доставленный, `ledger pending` — что ждёт решения.

- Набор решений идёт одной транзакцией: `ledger decide --brief N --set 1=confirm --set 2=personal --set 3=custom:{…}
  --set 4=defer --set 5=recorded:388,389`. Поля `custom`: `type`, `category`, `counterparty`, `model`,
  `amount`, `currency`, `method`, `status`, `date`, `note`, `split`.
- Один пункт без брифа, когда владелец ответил в чате: `ledger decide --proposal N --set …`, без `defer`; `N` —
  `proposals.id`, последняя версия.
- Запомнить ответ — `ledger rule add`, `ledger note add`. Улики — `ledger evidence add|show`. Исправление проведённого —
  `ledger dispute open|resolve`: сторно и новая проводка. Предложить своё — `ledger propose <json>`.

## Параметры владельца

Лежат в `settings`, ставятся из seed: `ledger import business <файл>` рядом с базой. Значений в коде нет, кроме даты
загрузки карт.

- `owner_salary_rate` — число или `{"ГГГГ-ММ-ДД": ставка}`. Месяц судится по ставке своего первого дня, `ledger free` — по
  сегодняшней. Повышение, принятое до закрытия, — новая дата.
- `category_caps` — `{"категория": лимит в месяц}`, строка «Лимиты» в `ledger month brief`.
- Обязательства — `ledger import commitments <файл>`. С полем `account` (`card:1234`) проверка «карты покрывают списания»
  предупреждает за 3 дня; сегодняшние списания не считает.
- Решения по нестандартным строкам хаба (призы, возвраты) — `ledger import hub-exceptions <файл>`; повтор заменяет прежние
  из того же источника.

## Долги и сборщики мака

`ledger payables` — кому сколько и за какие дни, `ledger payroll rebuild` — свести сейчас. Таблицы выплат, карты и посты
собирает мак, потому что `gog` и сессия Telegram есть только там; события ждут в `~/.config/ledger/spool*`. Настройка и
задания launchd — `deploy/README.md`, «Задания на маке».
