package payroll

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/hub"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
	"github.com/goslingmanagment/ledger/internal/ts"
)

func openClawbackBook(t *testing.T) (*db.Store, time.Time) {
	t.Helper()
	ctx := context.Background()
	s, err := db.Open(filepath.Join(t.TempDir(), "clawbacks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := t0("2026-12-08T12:00:00+03:00")
	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO settings(key, value, note, updated_at) VALUES ('accrual_from', '2026-11-01', 'test', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, ts.Format(now))
	must(`INSERT INTO settings(key, value, note, updated_at) VALUES ('payroll_reports_from', '2026-11-18', 'test', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, ts.Format(now))
	must(`INSERT INTO settings(key, value, note, updated_at) VALUES ('payroll_basis_hub_from', '2026-11-18', 'test', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, ts.Format(now))
	must(`INSERT INTO settings(key, value, note, updated_at) VALUES ('hub_model_slugs', '{"model-a":"Alpha"}', 'test', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, ts.Format(now))

	if err := PutPeople(ctx, tx, []Person{
		{Slug: "alfa", Name: "Альфа", Aliases: []string{}, Status: "active", Position: "chatter", Workdays: []string{}, Models: []string{"Alpha"}},
		{Slug: "bravo", Name: "Браво", Aliases: []string{}, Status: "departed", Position: "chatter", Workdays: []string{}, Models: []string{"Alpha"}},
	}, "test", now); err != nil {
		t.Fatal(err)
	}
	must(`INSERT INTO events(id, source, kind, source_id, occurred_at, received_at, payload)
		VALUES (1, 'sheets', 'table', 'ev-1', ?, ?, '{}')`, ts.Format(now), ts.Format(now))
	must(`INSERT INTO payroll_tables(model, status, tabs, fetched_at, event_id) VALUES ('Alpha', 'ok', '["Альфа","Браво"]', ?, 1)`, ts.Format(now))
	must(`INSERT INTO payroll_tabs(model, name, person, rate, kv, status, listed, fetched_at, event_id, ok_event_id, ok_at) VALUES
		('Alpha', 'Альфа', 'alfa', 0.25, 200.00, 'ok', 1, ?, 1, 1, ?),
		('Alpha', 'Браво', 'bravo', 0.25, 9.00, 'ok', 1, ?, 1, 1, ?)`, ts.Format(now), ts.Format(now), ts.Format(now), ts.Format(now))

	// Booked shift report for alfa on 2026-12-05: 800.00 net at 25% = 200.00 + $0 fix (including 3 synthetic sales).
	must(`INSERT INTO hub_shift_reports(id, shift_id, version, person, report_date, submitted_at, total_micros, comment, current, payload, received_at, stored_at)
		VALUES (122, 190, 1, 'alfa', '2026-12-05', ?, 800000000, '', 1, '{}', ?, ?)`, ts.Format(now), ts.Format(now), ts.Format(now))
	must(`INSERT INTO hub_shift_report_lines(report_id, seq, transaction_ref, page_label, grp, net_micros, rule_share_micros, amount_micros, counted, added, disputed) VALUES
		(122, 1, '8001', 'page-a', 'own', 120000000, 120000000, 120000000, 1, 0, 0),
		(122, 2, '8002', 'page-a', 'own', 80000000, 80000000, 80000000, 1, 0, 0),
		(122, 3, '8003', 'page-a', 'own', 40000000, 40000000, 40000000, 1, 0, 0)`)
	eid, err := ledger.Post(ctx, tx, ledger.Entry{
		EffectiveAt: "2026-12-05",
		Kind:        KindAccrual,
		Memo:        "начисление Alpha/Альфа за 2026-12-05 из отчёта смены",
		Author:      author,
		SourceKey:   accrualKey("Alpha", "Альфа", "2026-12-05", 1, SourceReports),
		Lines: []ledger.Line{
			{Account: salary, Amount: money.MustParse("200.00")},
			{Account: "payable:alfa", Amount: -money.MustParse("200.00")},
		},
	}, t0("2026-12-06T01:00:00+03:00"))
	if err != nil {
		t.Fatal(err)
	}
	must(`INSERT INTO report_accrual_entries(entry_id, net_micros, rate, fix_micros, hub_reports, sale_refs, hub_pots, pages)
		VALUES (?, 800000000, 0.25, 0, '[122]', '["8001","8002","8003"]', '[]', '[{"page":"page-a","micros":800000000}]')`, eid)
	must(`INSERT INTO payroll_days(model, name, person, date, week, amount, worked, pages, event_id)
		VALUES ('Alpha', 'Альфа', 'alfa', '2026-12-05', '2026-12-01', 200.00, 1, '{"page-a":800.00}', 1)`)

	// Booked shift report for departed bravo on 2026-12-05: $36 net at 25% = $9.00 balance (two $28 sales at 25% = $7 each, capped to $9 total!).
	must(`INSERT INTO hub_shift_reports(id, shift_id, version, person, report_date, submitted_at, total_micros, comment, current, payload, received_at, stored_at)
		VALUES (123, 191, 1, 'bravo', '2026-12-05', ?, 36000000, '', 1, '{}', ?, ?)`, ts.Format(now), ts.Format(now), ts.Format(now))
	must(`INSERT INTO hub_shift_report_lines(report_id, seq, transaction_ref, page_label, grp, net_micros, rule_share_micros, amount_micros, counted, added, disputed) VALUES
		(123, 1, '8101', 'page-a', 'own', 28000000, 28000000, 28000000, 1, 0, 0),
		(123, 2, '8102', 'page-a', 'own', 28000000, 28000000, 28000000, 1, 0, 0)`)
	eidB, err := ledger.Post(ctx, tx, ledger.Entry{
		EffectiveAt: "2026-12-05",
		Kind:        KindAccrual,
		Memo:        "начисление Alpha/Браво за 2026-12-05 из отчёта смены",
		Author:      author,
		SourceKey:   accrualKey("Alpha", "Браво", "2026-12-05", 1, SourceReports),
		Lines: []ledger.Line{
			{Account: salary, Amount: money.MustParse("9.00")},
			{Account: "payable:bravo", Amount: -money.MustParse("9.00")},
		},
	}, t0("2026-12-06T01:00:00+03:00"))
	if err != nil {
		t.Fatal(err)
	}
	must(`INSERT INTO report_accrual_entries(entry_id, net_micros, rate, fix_micros, hub_reports, sale_refs, hub_pots, pages)
		VALUES (?, 36000000, 0.25, 0, '[123]', '["8101","8102"]', '[]', '[{"page":"page-a","micros":36000000}]')`, eidB)
	must(`INSERT INTO payroll_days(model, name, person, date, week, amount, worked, pages, event_id)
		VALUES ('Alpha', 'Браво', 'bravo', '2026-12-05', '2026-12-01', 9.00, 1, '{"page-a":36.00}', 1)`)

	if err := rebuildFIFO(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return s, now
}

func checkPayableInvariant(t *testing.T, s *db.Store, slug string) {
	t.Helper()
	ctx := context.Background()
	var daysSum, cbSum, bal int64
	if err := s.RO.QueryRowContext(ctx, `SELECT COALESCE(SUM(unpaid), 0) FROM payable_days WHERE person = ?`, slug).Scan(&daysSum); err != nil {
		t.Fatal(err)
	}
	if err := s.RO.QueryRowContext(ctx, `SELECT COALESCE(SUM(unpaid), 0) FROM payable_clawbacks WHERE person = ?`, slug).Scan(&cbSum); err != nil {
		t.Fatal(err)
	}
	if err := s.RO.QueryRowContext(ctx, `SELECT COALESCE(balance_micros, 0) FROM v_payables WHERE person = ?`, slug).Scan(&bal); err != nil {
		t.Fatal(err)
	}
	if daysSum+cbSum != bal {
		t.Fatalf("%s invariant broken: payable_days(%d) + payable_clawbacks(%d) = %d != v_payables(%d)", slug, daysSum, cbSum, daysSum+cbSum, bal)
	}
}

func TestClawbacksEndToEndAndVoidBeforeAndAfterPayout(t *testing.T) {
	ctx := context.Background()
	s, now := openClawbackBook(t)

	// Mark clawbacks status active with zero pending and insert 3 synthetic deductions for alfa:
	// 8001 ($120, FanAlpha), 8002 ($80, FanAlpha), 8003 ($40, FanBeta) = $240 × 25% = $60.
	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.WriteClawbacksStatus(ctx, tx, hub.ClawbacksStatus{
		State: "ok", Rev: 3, LastOK: ts.Format(now),
	}, now); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		id, rev, txID, base int64
		fan                 string
	}{
		{1, 10, 8001, 120_000, "FanAlpha"},
		{2, 11, 8002, 80_000, "FanAlpha"},
		{3, 12, 8003, 40_000, "FanBeta"},
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO hub_clawbacks(
			id, reversal_id, reversal_kind, platform, transaction_id, page_label, model_slug,
			target, person, report_date, base_mills, counted_base_mills, state, fan_name, decided_at, updated_at)
			VALUES (?, ?, 'chargeback', 'onlyfans', ?, 'page-a', 'model-a', 'person', 'alfa', '2026-12-05', ?, ?, 'active', ?, ?, ?)`,
			r.id, r.rev, r.txID, r.base, r.base, r.fan, ts.Format(now), ts.Format(now)); err != nil {
			t.Fatal(err)
		}
	}
	var rep Report
	if err := reconcileClawbacks(ctx, tx, now, &rep); err != nil {
		t.Fatal(err)
	}
	if err := rebuildFIFO(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	checkPayableInvariant(t, s, "alfa")
	if got := balanceOf(t, s, "alfa"); got != m("140.00") {
		t.Fatalf("alfa balance after -$60 clawback = %d, want %d", got, m("140.00"))
	}

	// Verify PreparePayout: shift day intact, separate deduction line preserves fan case, to_pay passes!
	b := prepare(t, s, "alfa", ts.Format(now))
	if b.AmountMicros != m("140.00") {
		t.Fatalf("prepare amount = %d, want %d", b.AmountMicros, m("140.00"))
	}
	addsUp(t, b)
	if !strings.Contains(b.Message, "вычет чарджбэки 05.12 (FanAlpha ×2, FanBeta): 240.00 × 25% = −60") {
		t.Fatalf("unexpected deduction line in message:\n%s", b.Message)
	}
	for _, fl := range b.Flags {
		if fl.Kind == "to_pay" && fl.Blocker {
			t.Fatalf("unexpected to_pay blocker: %+v", fl)
		}
	}
	chk, err := Check(ctx, s.RO)
	if err != nil {
		t.Fatal(err)
	}
	for _, pc := range chk.People {
		if pc.Person == "alfa" && !pc.OK {
			t.Fatalf("payables.Check failed for alfa: %+v", pc)
		}
	}

	// Verify GET /v1/payouts/person returns deductions without rate/base and excludes them from adjustments.
	pp, err := ReadPersonPay(ctx, s.RO, "alfa", "2026-12-01", "2026-12-08", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(pp.Adjustments) != 0 {
		t.Fatalf("clawbacks leaked into adjustments: %+v", pp.Adjustments)
	}
	if len(pp.Deductions) != 3 || pp.Deductions[0].State != "open" {
		t.Fatalf("expected 3 open deductions in person pay, got %+v", pp.Deductions)
	}
	rawPP, _ := json.Marshal(pp.Deductions)
	if strings.Contains(string(rawPP), "rate") || strings.Contains(string(rawPP), "base") {
		t.Fatalf("person deductions must not expose rate or base: %s", rawPP)
	}

	// QuoteClawbacks returns booked base, rate, wantMicros, dayPaid=false.
	qAns, err := QuoteClawbacks(ctx, s.RO, []ClawbackQuoteRequest{
		{TransactionID: 8001, Person: "alfa", ReportDate: "2026-12-05", ModelSlug: "model-a", BaseMills: 120_000},
	})
	if err != nil || len(qAns.Items) != 1 || qAns.Items[0].WantMicros != m("30") || qAns.Items[0].DayPaid {
		t.Fatalf("unexpected quote: %+v err=%v", qAns, err)
	}

	// Void #3 (FanBeta, $10) BEFORE payout → reversed cleanly via ledger.Reverse!
	t1 := now.Add(10 * time.Minute)
	tx, err = s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE hub_clawbacks SET state = 'cancelled', updated_at = ? WHERE id = 3`, ts.Format(t1)); err != nil {
		t.Fatal(err)
	}
	if err := reconcileClawbacks(ctx, tx, t1, &rep); err != nil {
		t.Fatal(err)
	}
	if err := rebuildFIFO(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkPayableInvariant(t, s, "alfa")
	if got := balanceOf(t, s, "alfa"); got != m("150.00") {
		t.Fatalf("alfa balance after pre-payout void = %d, want %d", got, m("150.00"))
	}

	// Pay alfa $150.00 after clawbacks → settles #1 and #2!
	t2 := now.Add(20 * time.Minute)
	tx, err = s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO documents(num, version, type, date, category, model, counterparty, amount, amount_micros, currency, method, status, note, author, origin, recorded_at)
		VALUES (77, 1, 'expense', '2026-12-08', 'Чаттер зарплата', 'Alpha', 'Альфа', '150.00', 150000000, 'USDT', 'Bybit', 'paid', '', 'test', 'test', ?)`, ts.Format(t2))
	if err != nil {
		t.Fatal(err)
	}
	docID, _ := res.LastInsertId()
	if _, err := ledger.Post(ctx, tx, ledger.Entry{
		EffectiveAt: "2026-12-08",
		Kind:        KindClearing,
		DocumentID:  docID,
		Author:      author,
		Memo:        "#77 выплата",
		Lines: []ledger.Line{
			{Account: "payable:alfa", Amount: money.MustParse("150.00")},
			{Account: suspense, Amount: -money.MustParse("150.00")},
		},
	}, t2); err != nil {
		t.Fatal(err)
	}
	if err := rebuildFIFO(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkPayableInvariant(t, s, "alfa")
	if got := balanceOf(t, s, "alfa"); got != 0 {
		t.Fatalf("alfa balance after full payout = %d, want 0", got)
	}
	var openCnt int
	_ = s.RO.QueryRowContext(ctx, `SELECT COUNT(*) FROM payable_clawbacks WHERE person = 'alfa' AND unpaid <> 0`).Scan(&openCnt)
	if openCnt != 0 {
		t.Fatalf("expected 0 open clawbacks after payout, got %d", openCnt)
	}

	// Void #1 ($30) AFTER payout → posts KindClawbackRestore (+30), never reverses the settled entry!
	t3 := now.Add(30 * time.Minute)
	tx, err = s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE hub_clawbacks SET state = 'cancelled', updated_at = ? WHERE id = 1`, ts.Format(t3)); err != nil {
		t.Fatal(err)
	}
	if err := reconcileClawbacks(ctx, tx, t3, &rep); err != nil {
		t.Fatal(err)
	}
	if err := rebuildFIFO(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkPayableInvariant(t, s, "alfa")
	if got := balanceOf(t, s, "alfa"); got != m("30") {
		t.Fatalf("alfa balance after post-payout void restore = %d, want %d", got, m("30"))
	}
	bAfter := prepare(t, s, "alfa", ts.Format(t3))
	addsUp(t, bAfter)
	if !strings.Contains(bAfter.Message, "возврат вычета 05.12 (FanAlpha: чарджбэк отменён): +30") {
		t.Fatalf("expected restore line in message:\n%s", bAfter.Message)
	}
}

func TestDepartedCumulativeCapNeverGoesNegative(t *testing.T) {
	ctx := context.Background()
	s, now := openClawbackBook(t)

	// Departed bravo has $9.00 balance and two $7.00 clawbacks ($28 × 25% each).
	// Cumulative cap must deduct $7.00 + $2.00 = $9.00 (waiving $5.00), leaving $0.00 balance and settled_by = [].
	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct{ id, rev, txID int64 }{{201, 21, 8101}, {202, 22, 8102}} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO hub_clawbacks(
			id, reversal_id, reversal_kind, platform, transaction_id, page_label, model_slug,
			target, person, report_date, base_mills, counted_base_mills, state, fan_name, decided_at, updated_at)
			VALUES (?, ?, 'chargeback', 'onlyfans', ?, 'page-a', 'model-a', 'person', 'bravo', '2026-12-05', 28000, 28000, 'active', 'FanB', ?, ?)`,
			r.id, r.rev, r.txID, ts.Format(now), ts.Format(now)); err != nil {
			t.Fatal(err)
		}
	}
	var rep Report
	if err := reconcileClawbacks(ctx, tx, now, &rep); err != nil {
		t.Fatal(err)
	}
	if err := rebuildFIFO(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	checkPayableInvariant(t, s, "bravo")
	if got := balanceOf(t, s, "bravo"); got != 0 {
		t.Fatalf("departed bravo balance = %d, want 0 (never negative!)", got)
	}
	var want1, waived1, want2, waived2 int64
	_ = s.RO.QueryRowContext(ctx, `SELECT want_micros, waived_micros FROM hub_clawbacks WHERE id = 201`).Scan(&want1, &waived1)
	_ = s.RO.QueryRowContext(ctx, `SELECT want_micros, waived_micros FROM hub_clawbacks WHERE id = 202`).Scan(&want2, &waived2)
	if want1 != m("7") || waived1 != 0 || want2 != m("2") || waived2 != m("5") {
		t.Fatalf("unexpected cumulative cap split: #201=(%d,%d) #202=(%d,%d)", want1, waived1, want2, waived2)
	}
	// QuoteClawbacks also applies cumulative cap across batch items.
	qAns, err := QuoteClawbacks(ctx, s.RO, []ClawbackQuoteRequest{
		{TransactionID: 8101, Person: "bravo", ReportDate: "2026-12-05", ModelSlug: "model-a", BaseMills: 28_000},
		{TransactionID: 8102, Person: "bravo", ReportDate: "2026-12-05", ModelSlug: "model-a", BaseMills: 28_000},
	})
	if err != nil || len(qAns.Items) != 2 || qAns.Items[0].WantMicros != 0 || qAns.Items[1].WantMicros != 0 {
		t.Fatalf("quote after balance=0 should be capped to 0: %+v err=%v", qAns, err)
	}
}

func TestFIFOPartialAdvanceAndExcludedFreshShift(t *testing.T) {
	mp := money.MustParse
	// Scenario A: 5 days × $140 = $700, clawback -$100, arbitrary partial advance $200 → clawback STAYS OPEN!
	debtsA := []debt{
		{kind: "day", date: "2026-12-01", model: "Alpha", name: "A", entry: 1, recordedAt: "2026-12-02T01:00:00+03:00", amount: mp("140")},
		{kind: "day", date: "2026-12-02", model: "Alpha", name: "A", entry: 2, recordedAt: "2026-12-03T01:00:00+03:00", amount: mp("140")},
		{kind: "day", date: "2026-12-03", model: "Alpha", name: "A", entry: 3, recordedAt: "2026-12-04T01:00:00+03:00", amount: mp("140")},
		{kind: "day", date: "2026-12-04", model: "Alpha", name: "A", entry: 4, recordedAt: "2026-12-05T01:00:00+03:00", amount: mp("140")},
		{kind: "day", date: "2026-12-05", model: "Alpha", name: "A", entry: 5, recordedAt: "2026-12-06T01:00:00+03:00", amount: mp("140")},
	}
	cbsA := []clawbackFIFO{{entry: 10, clawbackID: 1, date: "2026-12-07", reportDate: "2026-12-05", tabModel: "Alpha", recordedAt: "2026-12-07T10:00:00+03:00", amount: -mp("100")}}
	paysA := []payment{{date: "2026-12-08", num: 50, entry: 20, recordedAt: "2026-12-08T12:00:00+03:00", isClearing: true, amount: mp("200")}}
	resA := fifoWithClawbacks(debtsA, paysA, cbsA, false)
	if resA.clawbacks[0].paid != 0 {
		t.Fatalf("partial $200 advance must leave clawback open, got paid=%d", resA.clawbacks[0].paid)
	}

	// Scenario B: day 05 = $500.40 + fresh shift 06 = $15.60 booked before payout; clawback -$100 for 05.12;
	// owner pays $400 (rounded from $400.40) excluding fresh 06 → day-boundary cutoff settles clawback & leaves 06 unpaid!
	debtsB := []debt{
		{kind: "day", date: "2026-12-05", model: "Alpha", name: "A", entry: 1, recordedAt: "2026-12-06T01:00:00+03:00", amount: mp("500.40")},
		{kind: "day", date: "2026-12-06", model: "Alpha", name: "A", entry: 2, recordedAt: "2026-12-07T16:37:00+03:00", amount: mp("15.60")},
	}
	cbsB := []clawbackFIFO{{entry: 10, clawbackID: 1, date: "2026-12-07", reportDate: "2026-12-05", tabModel: "Alpha", recordedAt: "2026-12-07T12:00:00+03:00", amount: -mp("100")}}
	paysB := []payment{{date: "2026-12-07", num: 51, entry: 21, recordedAt: "2026-12-07T22:45:00+03:00", isClearing: true, amount: mp("400")}}
	resB := fifoWithClawbacks(debtsB, paysB, cbsB, false)
	if resB.clawbacks[0].paid != -mp("100") {
		t.Fatalf("day-boundary payout excluding fresh shift must settle clawback, got paid=%d", resB.clawbacks[0].paid)
	}
	if resB.debts[0].amount-resB.debts[0].paid != mp("0.40") || resB.debts[1].amount-resB.debts[1].paid != mp("15.60") {
		t.Fatalf("unexpected remaining debts after day-boundary payout: %+v", resB.debts)
	}
}

func TestPrepareAbsentGateAndPendingBlocker(t *testing.T) {
	ctx := context.Background()
	s, now := openClawbackBook(t)

	// 1. State absent → zero clawback blockers!
	tx, _ := s.RW.BeginTx(ctx, nil)
	_ = hub.WriteClawbacksStatus(ctx, tx, hub.ClawbacksStatus{State: "absent"}, now)
	_ = tx.Commit()
	b := prepare(t, s, "alfa", ts.Format(now))
	flags := flagKinds(b)
	if flags["hub_chargeback"] || flags["hub_chargebacks"] || flags["hub_chargeback_applying"] {
		t.Fatalf("absent state must produce zero clawback flags, got %+v", b.Flags)
	}

	// 2. Active state with pending event for alfa → hard blocker hub_chargeback!
	tx, _ = s.RW.BeginTx(ctx, nil)
	_ = hub.WriteClawbacksStatus(ctx, tx, hub.ClawbacksStatus{
		State: "ok", Rev: 1, LastOK: ts.Format(now),
		Pending: []hub.ReversalDeductionPending{
			{ReversalID: 99, TransactionID: 8001, PageLabel: "page-a", ModelSlug: "model-a", Person: "alfa", ReportDate: "2026-12-05", CountedBaseMills: 200_000, Since: ts.Format(now)},
		},
	}, now)
	_ = tx.Commit()
	b = prepare(t, s, "alfa", ts.Format(now))
	if !flagKinds(b)["hub_chargeback"] || b.Blockers == 0 {
		t.Fatalf("expected hub_chargeback blocker, got flags %+v", b.Flags)
	}
}

// clawbackPass runs what Rebuild does for clawbacks: reconcile them against the books, then FIFO.
func clawbackPass(t *testing.T, s *db.Store, at time.Time) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var rep Report
	if err := reconcileClawbacks(ctx, tx, at, &rep); err != nil {
		t.Fatal(err)
	}
	if err := rebuildFIFO(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// putClawback mirrors one Hub person deduction row (state active or cancelled).
func putClawback(t *testing.T, s *db.Store, id, txID int64, person, reportDate string, baseMills int64, state string, at time.Time) {
	t.Helper()
	if _, err := s.RW.ExecContext(context.Background(), `INSERT INTO hub_clawbacks(
		id, reversal_id, reversal_kind, platform, transaction_id, page_label, model_slug,
		target, person, report_date, base_mills, counted_base_mills, state, fan_name, decided_at, updated_at)
		VALUES (?, ?, 'chargeback', 'onlyfans', ?, 'page-a', 'model-a', 'person', ?, ?, ?, ?, ?, 'FanAlpha', ?, ?)
		ON CONFLICT(id) DO UPDATE SET state = excluded.state, updated_at = excluded.updated_at`,
		id, id+1000, txID, person, reportDate, baseMills, baseMills, state, ts.Format(at), ts.Format(at)); err != nil {
		t.Fatal(err)
	}
}

func putClawbacksOK(t *testing.T, s *db.Store, rev, appliedRev int64, at time.Time) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := hub.WriteClawbacksStatus(ctx, tx, hub.ClawbacksStatus{State: "ok", Rev: rev, AppliedRev: appliedRev, LastOK: ts.Format(at)}, at); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func clawbackRow(t *testing.T, s *db.Store, id int64) (want int64, problem string, capMicros sql.NullInt64) {
	t.Helper()
	if err := s.RO.QueryRowContext(context.Background(), `SELECT COALESCE(want_micros, 0), problem, cap_micros FROM hub_clawbacks WHERE id = ?`, id).
		Scan(&want, &problem, &capMicros); err != nil {
		t.Fatal(err)
	}
	return want, problem, capMicros
}

func clawbackEntryCount(t *testing.T, s *db.Store) int {
	t.Helper()
	var n int
	if err := s.RO.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM entries e LEFT JOIN entries o ON o.id = e.reverses_id
		WHERE e.kind IN (?, ?) OR o.kind IN (?, ?)`, KindClawback, KindClawbackRestore, KindClawback, KindClawbackRestore).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func payablesBalance(t *testing.T, s *db.Store, slug string) int64 {
	t.Helper()
	var bal int64
	if err := s.RO.QueryRowContext(context.Background(), `SELECT COALESCE(balance_micros, 0) FROM v_payables WHERE person = ?`, slug).Scan(&bal); err != nil {
		t.Fatal(err)
	}
	return bal
}

// payClearing books a payout of amount to the person (a paid document cleared on payable:<slug>).
func payClearing(t *testing.T, s *db.Store, num int, slug, counterparty, amount string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO documents(num, version, type, date, category, model, counterparty, amount, amount_micros, currency, method, status, note, author, origin, recorded_at)
		VALUES (?, 1, 'expense', ?, 'Чаттер зарплата', 'Alpha', ?, ?, ?, 'USDT', 'Bybit', 'paid', '', 'test', 'test', ?)`,
		num, ts.Date(at), counterparty, amount, m(amount), ts.Format(at))
	if err != nil {
		t.Fatal(err)
	}
	docID, _ := res.LastInsertId()
	if _, err := ledger.Post(ctx, tx, ledger.Entry{
		EffectiveAt: ts.Date(at),
		Kind:        KindClearing,
		DocumentID:  docID,
		Author:      author,
		Memo:        "выплата",
		Lines: []ledger.Line{
			{Account: "payable:" + slug, Amount: money.MustParse(amount)},
			{Account: suspense, Amount: -money.MustParse(amount)},
		},
	}, at); err != nil {
		t.Fatal(err)
	}
	if err := rebuildFIFO(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// addDepartedDay books a departed person charlie's report day 2026-12-05 with one sale 8301 of net at 25%.
func addDepartedDay(t *testing.T, s *db.Store, net string, now time.Time) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := PutPeople(ctx, tx, []Person{
		{Slug: "charlie", Name: "Чарли", Aliases: []string{}, Status: "departed", Position: "chatter", Workdays: []string{}, Models: []string{"Alpha"}},
	}, "test", now); err != nil {
		t.Fatal(err)
	}
	netMicros := m(net)
	pay := money.Micros(netMicros / 4)
	must(`INSERT INTO payroll_tabs(model, name, person, rate, kv, status, listed, fetched_at, event_id, ok_event_id, ok_at) VALUES
		('Alpha', 'Чарли', 'charlie', 0.25, ?, 'ok', 1, ?, 1, 1, ?)`, pay.Float(), ts.Format(now), ts.Format(now))
	must(`INSERT INTO hub_shift_reports(id, shift_id, version, person, report_date, submitted_at, total_micros, comment, current, payload, received_at, stored_at)
		VALUES (130, 199, 1, 'charlie', '2026-12-05', ?, ?, '', 1, '{}', ?, ?)`, ts.Format(now), netMicros, ts.Format(now), ts.Format(now))
	must(`INSERT INTO hub_shift_report_lines(report_id, seq, transaction_ref, page_label, grp, net_micros, rule_share_micros, amount_micros, counted, added, disputed)
		VALUES (130, 1, '8301', 'page-a', 'own', ?, ?, ?, 1, 0, 0)`, netMicros, netMicros, netMicros)
	eid, err := ledger.Post(ctx, tx, ledger.Entry{
		EffectiveAt: "2026-12-05",
		Kind:        KindAccrual,
		Memo:        "начисление Alpha/Чарли за 2026-12-05 из отчёта смены",
		Author:      author,
		SourceKey:   accrualKey("Alpha", "Чарли", "2026-12-05", 1, SourceReports),
		Lines: []ledger.Line{
			{Account: salary, Amount: pay},
			{Account: "payable:charlie", Amount: -pay},
		},
	}, t0("2026-12-06T01:00:00+03:00"))
	if err != nil {
		t.Fatal(err)
	}
	must(`INSERT INTO report_accrual_entries(entry_id, net_micros, rate, fix_micros, hub_reports, sale_refs, hub_pots, pages)
		VALUES (?, ?, 0.25, 0, '[130]', '["8301"]', '[]', json_array(json_object('page', 'page-a', 'micros', ?)))`, eid, netMicros, netMicros)
	if err := rebuildFIFO(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// Hub's rev reaches Hub's copy lock only once the books took it: a mirrored rev the rebuild has not applied yet
// is the applied one in the brief and blocks the payout.
func TestPrepareChargebacksRevIsTheAppliedOne(t *testing.T) {
	s, now := openClawbackBook(t)
	putClawbacksOK(t, s, 2, 1, now)
	b := prepare(t, s, "alfa", ts.Format(now))
	if b.Chargebacks == nil || b.Chargebacks.Rev != 1 {
		t.Fatalf("chargebacks %+v: want rev 1 (applied)", b.Chargebacks)
	}
	blocked := false
	for _, f := range b.Flags {
		if f.Kind == "hub_chargebacks" && f.Blocker {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("no hub_chargebacks blocker while the books lag: %+v", b.Flags)
	}

	putClawbacksOK(t, s, 2, 2, now)
	b = prepare(t, s, "alfa", ts.Format(now))
	if b.Chargebacks == nil || b.Chargebacks.Rev != 2 || flagKinds(b)["hub_chargebacks"] {
		t.Fatalf("applied: chargebacks %+v flags %+v", b.Chargebacks, b.Flags)
	}
}

// A sale found neither in the booked version nor in the mirror's current one waits («not_booked_yet»), unless a clean
// current report of that day leaves it out: then nothing is deducted. A booked sale is deducted.
func TestClawbackOfASaleNotInTheBooks(t *testing.T) {
	s, now := openClawbackBook(t)
	putClawbacksOK(t, s, 1, 1, now)
	// 12-07: a clean current report of alfa that does not have sale 8021.
	if _, err := s.RW.Exec(`INSERT INTO hub_shift_reports(id, shift_id, version, person, report_date, submitted_at, total_micros, comment, current, payload, received_at, stored_at)
		VALUES (124, 192, 1, 'alfa', '2026-12-07', ?, 50000000, '', 1, '{}', ?, ?)`, ts.Format(now), ts.Format(now), ts.Format(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RW.Exec(`INSERT INTO hub_shift_report_lines(report_id, seq, transaction_ref, page_label, grp, net_micros, rule_share_micros, amount_micros, counted, added, disputed)
		VALUES (124, 1, '8020', 'page-a', 'own', 50000000, 50000000, 50000000, 1, 0, 0)`); err != nil {
		t.Fatal(err)
	}
	// 12-09: the only current version was stored with a problem.
	if _, err := s.RW.Exec(`INSERT INTO hub_shift_reports(id, shift_id, version, person, report_date, submitted_at, total_micros, comment, current, problem, payload, received_at)
		VALUES (125, 193, 1, 'alfa', '2026-12-09', ?, 0, '', 1, 'unknown_page', '{}', ?)`, ts.Format(now), ts.Format(now)); err != nil {
		t.Fatal(err)
	}
	putClawback(t, s, 31, 8010, "alfa", "2026-12-06", 40_000, "active", now)  // no report of the day in the mirror
	putClawback(t, s, 32, 8021, "alfa", "2026-12-07", 40_000, "active", now)  // a clean report without the sale
	putClawback(t, s, 33, 8030, "alfa", "2026-12-09", 40_000, "active", now)  // the day's version has a problem
	putClawback(t, s, 34, 8001, "alfa", "2026-12-05", 120_000, "active", now) // booked
	clawbackPass(t, s, now)

	for _, c := range []struct {
		id      int64
		want    int64
		problem string
	}{{31, 0, "not_booked_yet"}, {32, 0, ""}, {33, 0, "not_booked_yet"}, {34, m("30"), ""}} {
		want, problem, _ := clawbackRow(t, s, c.id)
		if want != c.want || problem != c.problem {
			t.Errorf("clawback %d: want %d problem %q, expected %d %q", c.id, want, problem, c.want, c.problem)
		}
	}
	if got := balanceOf(t, s, "alfa"); got != m("170") {
		t.Fatalf("alfa balance = %d, want 170 (only the booked sale deducted)", got)
	}
	checkPayableInvariant(t, s, "alfa")
	if !flagKinds(prepare(t, s, "alfa", ts.Format(now)))["hub_chargeback_applying"] {
		t.Fatal("a deduction waiting for its report must block the payout")
	}
}

// A departed person's settled deduction re-decided to a smaller base (Hub cancels the row and inserts a new one): the
// restore gives the balance back to the new row, so the person keeps the difference only, and later passes post nothing.
func TestDepartedReDecidedDeductionUsesTheRestoredBalance(t *testing.T) {
	for _, c := range []struct {
		name, net string
		pay       string // a payout settling the first deduction; empty — it closes by itself at zero balance
	}{
		{name: "closed at zero", net: "160"},
		{name: "settled by a payout", net: "400", pay: "60"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, now := openClawbackBook(t)
			putClawbacksOK(t, s, 1, 1, now)
			addDepartedDay(t, s, c.net, now)
			putClawback(t, s, 41, 8301, "charlie", "2026-12-05", 160_000, "active", now) // 160 × 25% = 40
			clawbackPass(t, s, now)
			if want, _, _ := clawbackRow(t, s, 41); want != m("40") {
				t.Fatalf("first deduction = %d, want 40", want)
			}
			if c.pay != "" {
				payClearing(t, s, 90, "charlie", "Чарли", c.pay, now.Add(10*time.Minute))
			}
			if bal := payablesBalance(t, s, "charlie"); bal != 0 {
				t.Fatalf("balance before the re-decision = %d, want 0", bal)
			}

			at := now.Add(20 * time.Minute)
			putClawback(t, s, 41, 8301, "charlie", "2026-12-05", 160_000, "cancelled", at)
			putClawback(t, s, 42, 8301, "charlie", "2026-12-05", 80_000, "active", at) // 80 × 25% = 20
			clawbackPass(t, s, at)
			want, _, capMicros := clawbackRow(t, s, 42)
			if want != m("20") || !capMicros.Valid || capMicros.Int64 != m("40") {
				t.Fatalf("new row: want %d cap %+v, expected 20 and cap 40", want, capMicros)
			}
			if bal := payablesBalance(t, s, "charlie"); bal != m("20") {
				t.Fatalf("balance = %d, want 20", bal)
			}
			checkPayableInvariant(t, s, "charlie")

			n := clawbackEntryCount(t, s)
			for i := 1; i <= 2; i++ {
				clawbackPass(t, s, at.Add(time.Duration(i)*time.Minute))
			}
			if got := clawbackEntryCount(t, s); got != n {
				t.Fatalf("later passes posted %d entries", got-n)
			}
			if bal := payablesBalance(t, s, "charlie"); bal != m("20") {
				t.Fatalf("balance after later passes = %d, want 20", bal)
			}
		})
	}
}

// An advance with an open deduction: nothing to pay, and the lines (advance included) still add up to the debt, with no
// false «fifo».
func TestPrepareAdvanceWithOpenDeduction(t *testing.T) {
	s, now := openClawbackBook(t)
	putClawbacksOK(t, s, 1, 1, now)
	payClearing(t, s, 91, "alfa", "Альфа", "250", now) // 200 owed: 50 paid ahead
	at := now.Add(10 * time.Minute)
	putClawback(t, s, 51, 8001, "alfa", "2026-12-05", 120_000, "active", at)
	putClawback(t, s, 52, 8002, "alfa", "2026-12-05", 80_000, "active", at)
	putClawback(t, s, 53, 8003, "alfa", "2026-12-05", 40_000, "active", at) // 240 × 25% = 60
	clawbackPass(t, s, at)

	b := prepare(t, s, "alfa", ts.Format(at))
	if b.AmountMicros != -m("110") {
		t.Fatalf("amount = %d, want -110", b.AmountMicros)
	}
	if flagKinds(b)["fifo"] {
		t.Fatalf("false fifo flag: %+v", b.Flags)
	}
	var pay, shown int64
	for _, l := range b.Lines {
		pay += l.PayMicros
		shown += l.ShownMicros
	}
	if pay != b.AmountMicros || shown != b.AmountMicros {
		t.Fatalf("lines pay %d shown %d, amount %d: %+v", pay, shown, b.AmountMicros, b.Lines)
	}
	if !strings.Contains(b.Nothing, "минус 110.00") || !strings.Contains(b.Nothing, "вперёд 50.00") {
		t.Fatalf("nothing = %q", b.Nothing)
	}
}
