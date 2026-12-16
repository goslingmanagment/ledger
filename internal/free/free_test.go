package free

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
	"github.com/goslingmanagment/ledger/internal/ts"
)

func openDB(t *testing.T) (*db.Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	s, err := db.Open(filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return s, ctx
}

func post(t *testing.T, s *db.Store, ctx context.Context, date string, lines ...ledger.Line) {
	t.Helper()
	if _, err := ledger.Post(ctx, s.RW, ledger.Entry{EffectiveAt: date, Kind: "test", Author: "test", Lines: lines}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func line(acct, v string) ledger.Line { return ledger.Line{Account: acct, Amount: money.MustParse(v)} }

func set(t *testing.T, s *db.Store, k, v string) {
	t.Helper()
	if _, err := s.RW.Exec(`INSERT INTO settings(key, value, updated_at) VALUES (?, ?, 'x') ON CONFLICT(key) DO UPDATE SET value = excluded.value`, k, v); err != nil {
		t.Fatal(err)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.006 }

// Wednesday 2026-11-04: the next withdrawal is Monday 09.11, the money arrives on 10.11.
func TestFreeBreakdown(t *testing.T) {
	s, ctx := openDB(t)
	now, _ := ts.Parse("2026-11-04T12:00:00+03:00")
	post(t, s, ctx, "2026-10-01", line("bybit", "10000.00"), line("opening", "-10000.00"))
	post(t, s, ctx, "2026-10-01", line("cincin_wallet", "100.00"), line("opening", "-100.00"))
	post(t, s, ctx, "2026-10-01", line("card:1111", "50.00"), line("opening", "-50.00"))
	post(t, s, ctx, "2026-10-01", line("card:2222", "70.00"), line("opening", "-70.00")) // frozen
	post(t, s, ctx, "2026-10-02", line("expense:chatter_salary", "1200.00"), line("payable:petr", "-1200.00"))
	post(t, s, ctx, "2026-10-02", line("expense:chatter_salary", "300.00"), line("payable:vasya", "-300.00"))
	post(t, s, ctx, "2026-10-02", line("prepaid:svc", "999.00"), line("opening", "-999.00")) // not liquid
	set(t, s, "frozen_accounts", `["card:2222"]`)
	set(t, s, "owner_salary_rate", "3100")
	tx, _ := s.RW.BeginTx(ctx, nil)
	if _, err := ImportCommitments(ctx, tx, []CommitmentSeed{
		{Kind: "subscription", Name: "Сервис А", Amount: "200.00", Period: "month", NextDue: "2026-11-07"},
		{Kind: "subscription", Name: "Сервис Б", Amount: "60.00", Period: "month", NextDue: "2026-11-20"},
		{Kind: "contractor", Name: "Подрядчик", Amount: "40.00", Period: "week", NextDue: "2026-11-06"},
		{Kind: "reinvest", Name: "Статья роста", Amount: "2500.00", Period: "once", NextDue: "2026-11-25", Until: "2026-11-30"},
		{Kind: "subscription", Name: "Закончилась", Amount: "999.00", Period: "month", NextDue: "2026-01-01", Until: "2026-10-01"},
	}, "t", now); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	// A salary row of the month with a part moved in advance from October counts for November.
	for _, d := range []ledger.Document{
		{Num: 1, Date: "2026-11-02", Type: "expense", Category: "Owner зарплата", Counterparty: "В", Model: "—", Amount: "500.00", Currency: "USDT", Method: "P2P (Bybit)", Status: "paid", Note: "транш", Author: "t", Origin: "t"},
		{Num: 2, Date: "2026-10-31", Type: "expense", Category: "Owner зарплата", Counterparty: "В", Model: "—", Amount: "300.00", Currency: "USDT", Method: "P2P (Bybit)", Status: "paid", Note: "аванс {за 2026-11: 300}", Author: "t", Origin: "t"},
		{Num: 3, Date: "2026-10-20", Type: "expense", Category: "Чаттер зарплата", Counterparty: "Пётр", Model: "Alfa", Amount: "800.00", Currency: "USDT", Method: "Internal Transfer (Bybit)", Status: "paid", Note: "выплата", Author: "t", Origin: "t"},
		{Num: 4, Date: "2026-09-01", Type: "expense", Category: "Чаттер зарплата", Counterparty: "Пётр", Model: "Alfa", Amount: "9999.00", Currency: "USDT", Method: "Internal Transfer (Bybit)", Status: "paid", Note: "старая", Author: "t", Origin: "t"},
	} {
		if _, _, err := ledger.PutDocument(ctx, s.RW, d, now); err != nil {
			t.Fatal(err)
		}
	}
	// No coverage yet: money in transit is unknown and stays out.
	a, err := Compute(ctx, s.RO, now)
	if err != nil {
		t.Fatal(err)
	}
	if a.NextIncome != "2026-11-10" {
		t.Fatalf("next income %s", a.NextIncome)
	}
	if !near(a.Liquid, 10150) || !near(a.Debts, 1500) {
		t.Fatalf("liquid %v debts %v", a.Liquid, a.Debts)
	}
	// Before 10.11: Сервис А 200 + two weeks of the contractor 80 (06.11 and... 13.11 is after).
	if !near(a.CommitmentsSoon, 240) {
		t.Fatalf("soon %v %+v", a.CommitmentsSoon, a.SoonItems)
	}
	// Month of fixed costs: 200 + 60 + 40 × 52/12 = 433.33; a week of payouts: 800 / 4 = 200.
	if !near(a.Cushion, 200+60+40*52.0/12+200) {
		t.Fatalf("cushion %v (%s)", a.Cushion, a.CushionNote)
	}
	if !near(a.FreeNow, 10150-1500-240-a.Cushion) {
		t.Fatalf("free now %v", a.FreeNow)
	}
	if a.TransitStatus != "unknown" || a.Expected != 0 {
		t.Fatalf("transit %s expected %v", a.TransitStatus, a.Expected)
	}
	// Later this month: Сервис Б 60, the contractor on 13, 20, 27 = 120, reinvest 2500, owner salary rest 3100 − 800 = 2300.
	if !near(a.CommitmentsLate, 60+120+2500+2300) {
		t.Fatalf("later %v %+v", a.CommitmentsLate, a.LaterItems)
	}
	if !near(a.FreeAfter, a.FreeNow-a.CommitmentsLate) {
		t.Fatalf("free after %v", a.FreeAfter)
	}
	// With a coverage: riding + available + hold reaching the withdrawal, at the average k.
	if _, err := s.RW.Exec(`INSERT INTO coverage_runs(as_of, started_at, finished_at, status) VALUES ('x', 'x', 'x', 'ok')`); err != nil {
		t.Fatal(err)
	}
	ins := func(state, avail string, est float64) {
		if _, err := s.RW.Exec(`INSERT INTO coverage_parts(page_label, payment_key, paid_at, avail_at, net, part, state, rate, est) VALUES ('p', 'k', 'x', ?, 1, 1, ?, 1, ?)`, avail, state, est); err != nil {
			t.Fatal(err)
		}
	}
	ins("riding", "2026-10-01T00:00:00.000+03:00", 1000)
	ins("page", "2026-11-01T00:00:00.000+03:00", 200)
	ins("hold", "2026-11-08T00:00:00.000+03:00", 300)
	ins("hold", "2026-11-12T00:00:00.000+03:00", 777) // after the withdrawal
	ins("stuck", "2026-10-01T00:00:00.000+03:00", 55)
	for _, k := range []float64{0.99, 1.01} {
		if _, err := s.RW.Exec(`INSERT INTO coverage_transfers(num, model, date, cut, amount, est, k) VALUES (?, 'M', '2026-10-01', 'x', 1, 1, ?)`, int(k*100), k); err != nil {
			t.Fatal(err)
		}
	}
	b, err := Compute(ctx, s.RO, now)
	if err != nil {
		t.Fatal(err)
	}
	if b.TransitStatus != "ok" || !near(b.Expected, 1500) {
		t.Fatalf("expected %v %s", b.Expected, b.ExpectedNote)
	}
	if !near(b.FreeAfter, b.FreeNow+1500-b.CommitmentsLate) {
		t.Fatalf("free after %v", b.FreeAfter)
	}
	set(t, s, "cushion", "1000")
	c, err := Compute(ctx, s.RO, now)
	if err != nil || c.Cushion != 1000 {
		t.Fatalf("owner's cushion %v %v", c.Cushion, err)
	}
	if err := Record(ctx, s.RW, c, now); err != nil {
		t.Fatal(err)
	}
	var freeNow sql.NullFloat64
	if err := s.RO.QueryRow(`SELECT free_now FROM v_free`).Scan(&freeNow); err != nil || !near(freeNow.Float64, c.FreeNow) {
		t.Fatalf("v_free %v %v", freeNow, err)
	}
}

// A movement that already left Bybit and has no journal row yet lowers the money at once.
func TestPendingMovementLowersLiquid(t *testing.T) {
	s, ctx := openDB(t)
	now, _ := ts.Parse("2026-11-04T12:00:00+03:00")
	post(t, s, ctx, "2026-10-01", line("bybit", "1000.00"), line("opening", "-1000.00"))
	if _, err := s.RW.Exec(`INSERT INTO events(source, source_id, kind, occurred_at, received_at, payload) VALUES
		('bybit', 'withdrawal:1', 'withdrawal', '2026-11-04T10:00:00.000+03:00', 'x', '{"direction":"expense","amount":"100","fee":"1.3","coin":"USDT"}'),
		('bybit', 'deposit:2', 'deposit', '2026-11-04T11:00:00.000+03:00', 'x', '{"direction":"income","amount":"50","coin":"USDT"}'),
		('bybit', 'withdrawal:3', 'withdrawal', '2026-11-04T11:30:00.000+03:00', 'x', '{"direction":"expense","amount":"1","coin":"BTC"}')`); err != nil {
		t.Fatal(err)
	}
	a, err := Compute(ctx, s.RO, now)
	if err != nil {
		t.Fatal(err)
	}
	if !near(a.Liquid, 1000-101.3+50) {
		t.Fatalf("liquid %v %+v", a.Liquid, a.LiquidItems)
	}
}

func TestCommitmentDates(t *testing.T) {
	at := func(s string) time.Time { v, _ := ts.Parse(s); return v }
	now := at("2026-11-04T15:00:00+03:00")
	to := at("2026-12-31T23:59:59+03:00")
	dates := func(c commitment) string {
		var out []string
		for _, d := range occurrences(c, now, to) {
			out = append(out, ts.Date(d))
		}
		return strings.Join(out, " ")
	}
	for name, tc := range map[string]struct {
		c    commitment
		want string
	}{
		"due today counts":      {commitment{period: "month", nextDue: "2026-11-04"}, "2026-11-04 2026-12-04"},
		"month end is kept":     {commitment{period: "month", nextDue: "2026-10-31"}, "2026-11-30 2026-12-31"},
		"overdue one-off owed":  {commitment{period: "once", nextDue: "2026-10-20"}, "2026-11-04"},
		"only a term":           {commitment{period: "once", until: "2026-11-30"}, "2026-11-30"},
		"recurring past skips":  {commitment{period: "week", nextDue: "2026-10-28"}, "2026-11-04 2026-11-11 2026-11-18 2026-11-25 2026-12-02 2026-12-09 2026-12-16 2026-12-23 2026-12-30"},
		"nothing to go by":      {commitment{period: "once"}, ""},
		"stops at its end date": {commitment{period: "month", nextDue: "2026-11-10", until: "2026-11-30"}, "2026-11-10"},
	} {
		if got := dates(tc.c); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// An advance to one person is not free money, and what cannot be withdrawn or has arrived is not expected.
func TestAdvanceAndExpected(t *testing.T) {
	s, ctx := openDB(t)
	now, _ := ts.Parse("2026-11-04T12:00:00+03:00")
	post(t, s, ctx, "2026-10-01", line("bybit", "1000.00"), line("opening", "-1000.00"))
	post(t, s, ctx, "2026-10-02", line("payable:petr", "100.00"), line("bybit", "-100.00")) // an advance
	post(t, s, ctx, "2026-10-02", line("expense:chatter_salary", "30.00"), line("payable:vasya", "-30.00"))
	if _, err := s.RW.Exec(`INSERT INTO coverage_runs(as_of, started_at, finished_at, status) VALUES ('x', 'x', 'x', 'ok')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RW.Exec(`INSERT INTO coverage_pages(page_label, model, channel, min_payout, as_of) VALUES ('small', 'M', 'Fansly', 100, 'x'), ('big', 'M', 'Fansly', 0, 'x')`); err != nil {
		t.Fatal(err)
	}
	ins := func(page, key, state string, transfer any, net, est float64) {
		t.Helper()
		if _, err := s.RW.Exec(`INSERT INTO coverage_parts(page_label, payment_key, paid_at, avail_at, net, part, state, rate, est, transfer_num)
			VALUES (?, ?, 'x', '2026-11-01T00:00:00.000+03:00', ?, ?, ?, 1, ?, ?)`, page, key, net, net, state, est, transfer); err != nil {
			t.Fatal(err)
		}
	}
	ins("small", "a", "page", nil, 10, 7)    // below the page's minimum: nothing leaves
	ins("big", "b", "page", nil, 200, 140)   // leaves
	ins("big", "c", "riding", nil, 100, 70)  // at the model
	ins("big", "d", "riding", 55, 1000, 700) // its transfer has arrived
	a, err := Compute(ctx, s.RO, now)
	if err != nil {
		t.Fatal(err)
	}
	if !near(a.Debts, 30) {
		t.Errorf("debts %v: an advance must not reduce other debts", a.Debts)
	}
	if !near(a.Expected, 210) {
		t.Errorf("expected %v, want 140 + 70", a.Expected)
	}
	// A deposit waiting for its row is in the cash already: it is not expected on top.
	if _, err := s.RW.Exec(`INSERT INTO events(source, source_id, kind, occurred_at, received_at, payload) VALUES
		('bybit', 'deposit:9', 'deposit', '2026-11-04T10:00:00.000+03:00', 'x', '{"direction":"income","amount":"70","coin":"USDT"}')`); err != nil {
		t.Fatal(err)
	}
	b, err := Compute(ctx, s.RO, now)
	if err != nil {
		t.Fatal(err)
	}
	if !near(b.Liquid, a.Liquid+70) || !near(b.Expected, 140) {
		t.Errorf("liquid %v → %v, expected %v", a.Liquid, b.Liquid, b.Expected)
	}
}

// The owner's rest of the month is counted by the rate in force today, not by the month still being closed.
func TestOwnerRestByTheRateInForce(t *testing.T) {
	s, ctx := openDB(t)
	now, _ := ts.Parse("2026-11-04T12:00:00+03:00")
	post(t, s, ctx, "2026-10-01", line("bybit", "10000.00"), line("opening", "-10000.00"))
	set(t, s, "owner_salary_rate", `{"2026-10-01": 3100, "2026-11-01": 3600}`)
	a, err := Compute(ctx, s.RO, now)
	if err != nil {
		t.Fatal(err)
	}
	if !near(a.CommitmentsLate, 3600) {
		t.Fatalf("later %v %+v", a.CommitmentsLate, a.LaterItems)
	}
}

// A commitment names the account it is paid from; Charges lists what falls due there.
func TestChargesByAccount(t *testing.T) {
	s, ctx := openDB(t)
	now, _ := ts.Parse("2026-11-04T12:00:00+03:00")
	post(t, s, ctx, "2026-10-01", line("card:1111", "50.00"), line("opening", "-50.00"))
	imp := func(items ...CommitmentSeed) error {
		tx, _ := s.RW.BeginTx(ctx, nil)
		defer tx.Rollback()
		if _, err := ImportCommitments(ctx, tx, items, "t", now); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := imp(CommitmentSeed{Kind: "subscription", Name: "Сервис", Amount: "10.00", Period: "month", NextDue: "2026-11-05", Account: "card:9999"}); err == nil {
		t.Fatal("an unknown account passed")
	}
	if err := imp(
		CommitmentSeed{Kind: "subscription", Name: "Сервис А", Amount: "40.00", Period: "month", NextDue: "2026-10-06", Account: "card:1111"},
		CommitmentSeed{Kind: "subscription", Name: "Сервис Б", Amount: "30.00", Period: "month", NextDue: "2026-11-05", Account: "card:1111"},
		CommitmentSeed{Kind: "subscription", Name: "Без счёта", Amount: "99.00", Period: "month", NextDue: "2026-11-05"},
	); err != nil {
		t.Fatal(err)
	}
	from, _ := ts.Parse("2026-11-05T00:00:00+03:00")
	got, err := Charges(ctx, s.RO, from, from.AddDate(0, 0, 2))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "Сервис Б" || got[0].Due != "2026-11-05" || got[1].Name != "Сервис А" || got[1].Due != "2026-11-06" || got[1].Account != "card:1111" {
		t.Fatalf("%+v", got)
	}
}

func TestCommitmentExpiryInCompute(t *testing.T) {
	s, ctx := openDB(t)
	now, _ := ts.Parse("2026-11-04T12:00:00+03:00")
	post(t, s, ctx, "2026-10-01", line("bybit", "1000"), line("opening", "-1000"))
	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := ImportCommitments(ctx, tx, []CommitmentSeed{
		{Kind: "subscription", Name: "expired", Amount: "80", Period: "month", NextDue: "2026-10-04", Until: "2026-11-03"},
		{Kind: "subscription", Name: "last day", Amount: "10", Period: "month", NextDue: "2026-10-04", Until: "2026-11-04"},
		{Kind: "subscription", Name: "ongoing", Amount: "20", Period: "month", NextDue: "2026-10-04"},
		{Kind: "other", Name: "term only", Amount: "40", Period: "once", Until: "2026-10-20"},
		{Kind: "other", Name: "overdue", Amount: "100", Period: "once", NextDue: "2026-10-10", Until: "2026-10-15"},
	}, "test", now); err != nil {
		t.Fatal(err)
	}
	a, err := Compute(ctx, tx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.SoonItems) != 4 || !near(a.CommitmentsSoon, 170) || !near(a.Cushion, 30) || !near(a.FreeNow, 800) {
		t.Fatalf("soon %+v, total %v, cushion %v, free %v", a.SoonItems, a.CommitmentsSoon, a.Cushion, a.FreeNow)
	}
	for _, item := range a.SoonItems {
		if item.Due != "2026-11-04" {
			t.Errorf("expected due today: %+v", item)
		}
	}
}
