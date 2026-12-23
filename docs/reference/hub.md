# Что ledger читает из хаба

Код: `internal/hub` (провод и зеркала), `internal/decisions`, `internal/pots/follow.go`, `internal/erasure`,
`internal/payroll/hubterms.go`. Договор каждой ленты описан в репозитории hub, `docs/agent-doors.md`. Ключ —
`LEDGER_HUB_AGENT_KEY`, адрес — `LEDGER_HUB_BASE_URL`.

## Джобы

Путь — от `/api/v1/agent/`. Команда запускает тот же проход сразу, рядом с базой.

| Джоб | Как часто | Читает | Право в хабе | Команда | Проверка в `ledger health` |
|---|---|---|---|---|---|
| `hub` | час | датасеты страниц: транзакции, выплаты площадок, балансы | `read:datasets`, `read:money` | `hub sync [--page]` | `hub status` |
| `hub-team` | час | `team/sales`: работы и продажи по неделям МСК с `hub_team_since` | `read:team`, `read:money` | `hub team-sync [--from --to]` | `hub status`, поле `team` |
| `hub-homes` | 5 мин | `sale-homes/feed`: чья продажа | `read:money` | `hub homes-sync` | «дома продаж хаба доходят» |
| `hub-decisions` | 5 мин | `sale-decisions/feed` | `read:money` | `hub decisions-sync` | «решения хаба о продажах доходят» |
| `hub-reports` | 5 мин | `shift-reports`: версии отчётов | `read:team`, `read:money` | `hub reports-sync` | «сданные в хабе отчёты сохраняются» |
| `hub-pots` | 5 мин | `pot-distributions/feed` | `read:money` | `hub pots-sync` | «общаки Workboard доходят» |
| `hub-terms` | 15 мин | `people`: люди, права, условия оплаты | `read:team`, `read:pay_terms` | `hub terms-sync` | «условия оплаты: реестр хаба и вкладки» |
| `hub-erasures` | 15 мин | `erasures`: всегда пуста | `read:team`, `read:money` | `hub erasures-sync` | нет |
| `hub-clawbacks` | минута | `reversal-deductions`, полный снимок с `ETag` | `read:money` | `hub clawbacks-sync` | «вычеты чарджбэков хаба доходят» |

Что доказано по страницам и неделям — `ledger hub status`, оборот месяца — `ledger hub net --month ГГГГ-ММ`. Запросы к
датасетам идут не чаще `settings.hub_rpm` в минуту: лимит хаба на адрес, локальный `hub sync` делит его со всем, что
ходит в хаб с этого мака.

## Как читаются ленты

- Курсор — строка `cursors` с именем `hub:…`. Страница ленты, её `held` и курсор пишутся одной транзакцией. Повтор той же
  версии ничего не меняет.
- **Короткая страница — не конец ленты:** `limit` считает и места, которые ключу не отдали. Конец — `more: false` или
  `next`, который не сдвинулся.
- **`held`** — изменение со страницей вне ключа ledger. Проверка красная, пока ключу в хабе не дадут эти страницы; тогда
  изменение приходит обычным курсором с новым местом в конце ленты. Версии различать по id, а не по месту.
- 404 до первого удачного чтения значит «хаб ленту ещё не выкатил», после него — поломка.
- Отказ, пробел или неполный ответ хаба — «неизвестно», никогда не ноль.
- Одна битая раздача не пускает всю страницу `pot-distributions/feed`: курсор стоит, `hub_pot_sync.state` = `error`, текст
  ошибки называет номер раздачи.

## Одна продажа, две ссылки

`hub_sales`, `hub_sale_decisions`, `hub_sale_homes` и строки отчётов хаба несут id хаба, строки черновиков агента
(`shift_report_lines`) — ссылку площадки. Покупка общака, старое решение и добавка несут ту, с которой записаны, и её не
меняют. Обе знает только зеркало `hub_transactions` (`key` — id хаба, `ref` — ссылка площадки), читается раз в час.
Вопрос «та же ли продажа» задавать через `internal/hub/salerefs.go`: `SaleRefsOf`, `PlatformRefs`, `SameSaleSQL`. Строки
отчётов с `hub_sales` напрямую не сводить.

## «Чья продажа»

Решает хаб: `hub sale decide|cancel|ask|answer|decisions|questions`. С `sale_decisions_hub_from` команды
`ledger decision add|applied|cancel` и `ledger question add|answer|drop` отвечают отказом с командой хаба, `list`
показывает историю. Действующее решение хаба видно в поле `agreement` строк `GET /v1/reports`. `sale_claims` и
`split_rules` — тоже история.

Решение вида `pot` джоб `hub-decisions` превращает в покупку прежнего общака ledger, пока день раньше
`pot_shares_hub_from`; отмена решения снимает её. Решение, которое не стало покупкой (нет общака, страница или день вне
него, продажу считает чей-то отчёт, продажи три часа нет в зеркалах), называет проверка.

## Стирание фанов

Хаб фанов не стирает: лента `erasures` остаётся и всегда пуста, джоб `hub-erasures` читает её вхолостую, в `hub_erasures`
строк нет.
