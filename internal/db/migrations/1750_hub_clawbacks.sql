-- Вычеты чарджбэков и возвратов из ЗП чаттеров: зеркало решений хаба (hub_clawbacks) и
-- производная очередь вычетов/возвратов (payable_clawbacks) рядом с payable_days.
-- Таблицы payable_days и v_payables не изменяются; до включения снимка в хабе (404)
-- поведение системы не меняется.

-- Разовый backfill версий отчётов хаба (hub_reports) на проведённых днях с 2026-11-18,
-- где миграция 1690 оставила пустой массив '[]', а net_micros совпадает с report_accruals.
UPDATE report_accrual_entries AS a
SET hub_reports = (
  SELECT r.hub_reports
  FROM v_booked_report_days b
  JOIN report_accruals r
    ON r.person = b.person
   AND r.day = b.day
   AND r.tab_model IS NOT NULL
   AND r.tab_name IS NOT NULL
   AND (r.tab_model || '/' || r.tab_name) = b.tab
  WHERE b.entry_id = a.entry_id
    AND r.hub_reports IS NOT NULL
    AND r.hub_reports <> '[]'
    AND r.net_micros = b.net_micros
  LIMIT 1
)
WHERE a.hub_reports = '[]'
  AND EXISTS (
    SELECT 1
    FROM v_booked_report_days b
    JOIN report_accruals r
      ON r.person = b.person
     AND r.day = b.day
     AND r.tab_model IS NOT NULL
     AND r.tab_name IS NOT NULL
     AND (r.tab_model || '/' || r.tab_name) = b.tab
    WHERE b.entry_id = a.entry_id
      AND b.day >= '2026-11-18'
      AND r.hub_reports IS NOT NULL
      AND r.hub_reports <> '[]'
      AND r.net_micros = b.net_micros
  );

CREATE TABLE hub_clawbacks (
  id                  INTEGER PRIMARY KEY,
  reversal_id         INTEGER NOT NULL,
  reversal_kind       TEXT    NOT NULL,
  platform            TEXT    NOT NULL,
  transaction_id      INTEGER NOT NULL,
  page_label          TEXT    NOT NULL,
  model_slug          TEXT    NOT NULL,
  target              TEXT    NOT NULL CHECK (target IN ('person', 'agency')),
  person              TEXT    NOT NULL DEFAULT '',
  report_date         TEXT    NOT NULL DEFAULT '',
  base_mills          INTEGER NOT NULL CHECK (base_mills >= 0),
  counted_base_mills  INTEGER NOT NULL DEFAULT 0 CHECK (counted_base_mills >= 0),
  state               TEXT    NOT NULL CHECK (state IN ('active', 'cancelled')),
  fan_name            TEXT    NOT NULL DEFAULT '',
  decided_at          TEXT    NOT NULL,
  tab_model           TEXT    NOT NULL DEFAULT '',
  rate                REAL    NOT NULL DEFAULT 0,
  applied_base_micros INTEGER NOT NULL DEFAULT 0,
  cap_micros          INTEGER,
  waived_micros       INTEGER NOT NULL DEFAULT 0,
  want_micros         INTEGER NOT NULL DEFAULT 0,
  problem             TEXT    NOT NULL DEFAULT '',
  updated_at          TEXT    NOT NULL
);

CREATE INDEX hub_clawbacks_person_date_idx ON hub_clawbacks(person, report_date);
CREATE INDEX hub_clawbacks_tx_idx ON hub_clawbacks(transaction_id);

CREATE TABLE payable_clawbacks (
  person     TEXT    NOT NULL,
  entry_id   INTEGER NOT NULL,
  clawback_id INTEGER NOT NULL,
  event_id   INTEGER NOT NULL,
  kind       TEXT    NOT NULL CHECK (kind IN ('deduct', 'restore')),
  date       TEXT    NOT NULL,
  report_date TEXT   NOT NULL,
  tab_model  TEXT    NOT NULL,
  amount     INTEGER NOT NULL,
  paid       INTEGER NOT NULL,
  unpaid     INTEGER NOT NULL,
  settled_by TEXT    NOT NULL DEFAULT '[]' CHECK (json_valid(settled_by)),
  PRIMARY KEY (person, entry_id)
);

CREATE INDEX payable_clawbacks_open_idx ON payable_clawbacks(person) WHERE unpaid <> 0;

INSERT INTO schema_docs(tbl, col, description) VALUES
  ('hub_clawbacks', '', 'Зеркало решений владельца по вычету чарджбэков и возвратов из хаба с расчётом суммы в ledger'),
  ('hub_clawbacks', 'id', 'Идентификатор строки решения в хабе (reversal_deductions.id)'),
  ('hub_clawbacks', 'reversal_id', 'Номер события возврата/чарджбэка в хабе (payment_reversals.id)'),
  ('hub_clawbacks', 'reversal_kind', 'Вид события площадки: chargeback или refund'),
  ('hub_clawbacks', 'platform', 'Площадка: onlyfans или fansly'),
  ('hub_clawbacks', 'transaction_id', 'Идентификатор исходной продажи в хабе (transactions.id)'),
  ('hub_clawbacks', 'page_label', 'Метка страницы хаба'),
  ('hub_clawbacks', 'model_slug', 'Слаг модели в хабе'),
  ('hub_clawbacks', 'target', 'Цель решения: person — вычет у человека, agency — списано на агентство'),
  ('hub_clawbacks', 'person', 'Код человека (people.slug) для цели person; пусто для agency'),
  ('hub_clawbacks', 'report_date', 'Дата отчёта смены (МСК, ГГГГ-ММ-ДД) исходной продажи'),
  ('hub_clawbacks', 'base_mills', 'Выбранная владельцем база вычета в тысячных доллара (0 — прощено)'),
  ('hub_clawbacks', 'counted_base_mills', 'Зачтённая в отчёте база продажи на момент решения в тысячных доллара'),
  ('hub_clawbacks', 'state', 'Состояние решения в хабе: active — действует, cancelled — отменено'),
  ('hub_clawbacks', 'fan_name', 'Имя фана для строки выплаты; очищается при стирании фана'),
  ('hub_clawbacks', 'decided_at', 'Когда владелец принял решение (ISO-8601)'),
  ('hub_clawbacks', 'tab_model', 'Имя модели вкладки ledger, с которой проведён вычет'),
  ('hub_clawbacks', 'rate', 'Ставка дня проведённого отчёта, по которой рассчитан вычет'),
  ('hub_clawbacks', 'applied_base_micros', 'Фактическая применённая база в микродолларах (не выше проведённой в отчёте)'),
  ('hub_clawbacks', 'cap_micros', 'Однократно зафиксированный потолок вычета для ушедшего чаттера в микродолларах (NULL — без потолка)'),
  ('hub_clawbacks', 'waived_micros', 'Прощённая на агентство часть вычета ушедшего чаттера в микродолларах'),
  ('hub_clawbacks', 'want_micros', 'Целевая сумма вычета в микродолларах после потолка'),
  ('hub_clawbacks', 'problem', 'Причина задержки проведения (not_booked_yet, change_dismissed или пусто)'),
  ('hub_clawbacks', 'updated_at', 'Когда строка зеркала или расчёта обновлена (МСК)'),

  ('payable_clawbacks', '', 'Производная таблица FIFO по вычетам и возвратам чарджбэков; перестраивается вместе с payable_days, сумма остатков обеих таблиц равна v_payables.balance_micros'),
  ('payable_clawbacks', 'person', 'Код человека (people.slug)'),
  ('payable_clawbacks', 'entry_id', 'Идентификатор активной проводки вычета или возврата (entries.id)'),
  ('payable_clawbacks', 'clawback_id', 'Идентификатор решения в hub_clawbacks'),
  ('payable_clawbacks', 'event_id', 'Номер события возврата в хабе (reversal_id)'),
  ('payable_clawbacks', 'kind', 'deduct — вычет из ЗП (amount < 0), restore — возврат ранее погашенного вычета (amount > 0)'),
  ('payable_clawbacks', 'date', 'Дата проводки (МСК, ГГГГ-ММ-ДД)'),
  ('payable_clawbacks', 'report_date', 'Дата смены исходной продажи (МСК, ГГГГ-ММ-ДД)'),
  ('payable_clawbacks', 'tab_model', 'Имя модели вкладки ledger'),
  ('payable_clawbacks', 'amount', 'Знаковая сумма проводки в микродолларах (< 0 для deduct, > 0 для restore)'),
  ('payable_clawbacks', 'paid', 'Погашенная часть в микродолларах (того же знака, что amount)'),
  ('payable_clawbacks', 'unpaid', 'Непогашенный остаток (amount - paid) в микродолларах'),
  ('payable_clawbacks', 'settled_by', 'JSON-массив номеров строк журнала выплаты (documents.num), закрывших вычет/возврат');
