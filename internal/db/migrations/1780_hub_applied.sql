-- До какого места ленты хаба учтены в начислениях: пишет только пересчёт долгов (payroll.Rebuild), в своей транзакции.
-- Рядом с местом, до которого лента прочитана, это и есть «ledger ещё считает» (GET /v1/state).
CREATE TABLE hub_applied (
  feed       TEXT PRIMARY KEY CHECK (feed IN ('team', 'decisions', 'saleHomes', 'reports', 'pots', 'clawbacks')),
  applied    TEXT NOT NULL,
  applied_at TEXT NOT NULL
);

INSERT INTO schema_docs(tbl, col, description) VALUES
  ('hub_applied', '', 'До какого места ленты хаба учтены в начислениях; пишет каждый пересчёт долгов в своей транзакции'),
  ('hub_applied', 'feed', 'Лента: team — люди, права и условия оплаты, decisions — решения о продажах, saleHomes — чья продажа, reports — сданные отчёты, pots — раздачи общаков, clawbacks — вычеты чарджбэков'),
  ('hub_applied', 'applied', 'Метка ленты, прочитанная в начале пересчёта; пусто — лента ещё не читалась. Сравнивать только на равенство с importedHub из GET /v1/state'),
  ('hub_applied', 'applied_at', 'Время пересчёта (МСК)');
