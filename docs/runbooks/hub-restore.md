# Хаб восстановлен из копии

Номера хаба пойдут заново от момента копии: версии отчётов, смены, места лент, решения, раздачи. Они совпадут с уже
прочитанными, и ledger молча примет новое за сохранённое. Всё ниже сделать до того, как ledger снова прочитает хаб.
Записи в прод-базы — по слову владельца. Сторона хаба: репозиторий hub, `docs/runbooks/business-backup.md`. Учения на
живой базе не было.

## 1. Остановить чтение

Отдельного выключателя у джоба нет, останавливаются все сразу. На VPS, `/opt/ledger`:
`LEDGER_SCHEDULER=off bash deploy/compose.sh up -d app`. Bybit и события мака потом догонятся сами.

Отдельно важно для `hub-clawbacks`: он читает полный снимок. Решения о вычетах, которых в восстановленном хабе нет, ledger
отменит, а по выплаченным проведёт возврат. Перед включением сверить активные строки `hub_clawbacks` с хабом. До этого
не решать чарджбэки в хабе и не запускать `ledger payout prepare --sync`: оба перечитывают снимок и без планировщика.

## 2. Поднять номера в хабе

В ledger взять максимумы, в хабе поднять последовательности выше них:

- отчёты: `SELECT max(id), max(shift_id) FROM hub_shift_reports` и курсор `hub:shift_reports`;
- дома продаж: `SELECT max(seq) FROM hub_sale_homes` и `hub_sale_homes_held`, курсор `hub:sale_homes`;
- раздачи: `SELECT max(id), max(seq) FROM hub_pot_distributions`,
  `SELECT max(distribution_id), max(seq) FROM hub_pot_distribution_held`, курсор `hub:pot_distributions`;
- решения: `SELECT max(id) FROM hub_sale_decisions`, курсор `hub:sale_decisions`.

Курсоры: `SELECT name, value FROM cursors WHERE name LIKE 'hub:%'`.

## 3. Перечитать ленты

- **Люди:** `UPDATE cursors SET value = '' WHERE name = 'hub:people'`, `ledger hub terms-sync`,
  `ledger payroll terms diff`.
- **Решения:** `UPDATE cursors SET value = '' WHERE name = 'hub:sale_decisions'`, `ledger hub decisions-sync`. Решения с
  номером выше последнего в восстановленном хабе он больше не знает: их покупки (`pot_sales.hub_decision_id`) сверить
  вручную.
- **Дома и раздачи:** прочитать с начала (без `since`) в копию базы и сверить с рабочей: ключи продаж и доли, состав
  раздач, сторно, `held`, записи, которые остались только в ledger. Затем одной транзакцией перенести зеркала вместе с
  курсорами, `hub_sale_homes_sync`, `hub_pot_sync` и `held`.
- **Отчёты:** курсор не трогать, если номера подняты. Версии из потерянного промежутка остаются историей. Смену, сданную
  заново, хаб пронумерует версией, которая у ledger уже есть, и она не примется: такие дни сверить руками через
  `ledger report days` и `ledger accruals diff`.

## 4. Включить

Расхождения по выплаченным дням отдать владельцу. Затем `bash deploy/compose.sh up -d app`, `ledger health --now`,
`ledger payables`.
