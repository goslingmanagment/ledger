package month

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
)

func TestDBSourceClawbackExpensesIncludesReversalsAndRestores(t *testing.T) {
	ctx := context.Background()
	s, err := db.Open(filepath.Join(t.TempDir(), "month_cb.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	msk := time.FixedZone("MSK", 3*3600)
	t1 := time.Date(2026, 12, 8, 12, 0, 0, 0, msk)
	t2 := time.Date(2026, 12, 9, 12, 0, 0, 0, msk)

	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Post -$80 deduction for Alpha (credits expense:chatter_salary by -80)
	e1, err := ledger.Post(ctx, tx, ledger.Entry{
		EffectiveAt: "2026-12-08",
		Kind:        "clawback:payroll",
		Memo:        "вычет #1",
		Author:      "payroll",
		SourceKey:   "clawback:payroll:Alpha/alfa:2026-12-05#1.1",
		Lines: []ledger.Line{
			{Account: "payable:alfa", Amount: money.MustParse("80")},
			{Account: "expense:chatter_salary", Amount: -money.MustParse("80"), Memo: "Alpha"},
		},
	}, t1)
	if err != nil {
		t.Fatal(err)
	}
	// Post -$20 deduction for Beta and reverse it on Dec 9 (reversal copies l.Memo = "Beta")
	e2, err := ledger.Post(ctx, tx, ledger.Entry{
		EffectiveAt: "2026-12-08",
		Kind:        "clawback:payroll",
		Memo:        "вычет #2",
		Author:      "payroll",
		SourceKey:   "clawback:payroll:Beta/alfa:2026-12-05#2.1",
		Lines: []ledger.Line{
			{Account: "payable:alfa", Amount: money.MustParse("20")},
			{Account: "expense:chatter_salary", Amount: -money.MustParse("20"), Memo: "Beta"},
		},
	}, t1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Reverse(ctx, tx, e2, ledger.Reversal{Author: "payroll", EffectiveAt: "2026-12-09", Memo: "сторно"}, t2); err != nil {
		t.Fatal(err)
	}
	// Post +$15 restore for Alpha on Dec 9
	_ = e1
	if _, err := ledger.Post(ctx, tx, ledger.Entry{
		EffectiveAt: "2026-12-09",
		Kind:        "clawback:restore",
		Memo:        "возврат #1",
		Author:      "payroll",
		SourceKey:   "clawback:restore:Alpha/alfa:2026-12-05#1.2",
		Lines: []ledger.Line{
			{Account: "payable:alfa", Amount: -money.MustParse("15")},
			{Account: "expense:chatter_salary", Amount: money.MustParse("15"), Memo: "Alpha"},
		},
	}, t2); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	src := DBSource{Ctx: ctx, Q: s.RO}
	gotDec8, err := src.ClawbackExpenses("2026-12", "2026-12-08")
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(gotDec8["Alpha"]-(-80)) > 1e-9 || math.Abs(gotDec8["Beta"]-(-20)) > 1e-9 {
		t.Fatalf("dec 8 clawback expenses = %+v", gotDec8)
	}
	gotDec9, err := src.ClawbackExpenses("2026-12", "2026-12-09")
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(gotDec9["Alpha"]-(-65)) > 1e-9 || math.Abs(gotDec9["Beta"]) > 1e-9 {
		t.Fatalf("dec 9 clawback expenses = %+v (want Alpha=-65, Beta=0)", gotDec9)
	}
}

// withClawbacks is the golden source with a chargeback deduction booked on Alfa's chatters this month.
type withClawbacks struct{ fakeSource }

func (withClawbacks) ClawbackExpenses(month, asDate string) (map[string]float64, error) {
	return map[string]float64{"Alfa": -106}, nil
}

// A deduction lowers the chatters' expense line and the total alike: the decision figure grows by it, and the card
// still adds up (Total = Chat + extras + Cats).
func TestCardClawbackLowersTotalAndRaisesDecision(t *testing.T) {
	g, rows := loadGolden(t)
	build := func(src Source) *Card {
		t.Helper()
		cv, err := BuildCover(goldenConfig(g), src, rows, parseT(g.AsOf))
		if err != nil {
			t.Fatal(err)
		}
		card, err := BuildCard(cv, "2026-09", g.Tabs)
		if err != nil {
			t.Fatal(err)
		}
		return card
	}
	plain, with := build(fakeSource{g}), build(withClawbacks{fakeSource{g}})
	if d := plain.Exp.Total - with.Exp.Total; math.Abs(d-106) > 1e-6 {
		t.Fatalf("Exp.Total %v → %v: want 106 less", plain.Exp.Total, with.Exp.Total)
	}
	if d := *with.Totals().Decision - *plain.Totals().Decision; math.Abs(d-106) > 1e-6 {
		t.Fatalf("decision %v → %v: want 106 more", *plain.Totals().Decision, *with.Totals().Decision)
	}
	var extras float64
	for _, x := range with.Exp.Extra {
		extras += x.Amount
	}
	if sum := with.Exp.Chat.Sum() + extras + with.Exp.Cats.Sum(); math.Abs(sum-with.Exp.Total) > 0.01 {
		t.Fatalf("Chat + extras + Cats = %v, Total %v", sum, with.Exp.Total)
	}
}
