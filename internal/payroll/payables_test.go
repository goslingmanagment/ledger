package payroll

import (
	"testing"

	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
)

func TestCheckRegistryOnlyDebt(t *testing.T) {
	s, ctx := openStore(t)
	now := t0("2026-11-16T10:00:00+03:00")
	if err := SetReportsFrom(ctx, s.RW, "2026-11-09", now); err != nil {
		t.Fatal(err)
	}
	if err := SetTermsHubFrom(ctx, s.RW, "2026-11-10", now); err != nil {
		t.Fatal(err)
	}
	execSQL(t, s, `INSERT INTO hub_people(hub_id, code, kind, role, state, display_name, logins, updated_at, stored_at)
		VALUES (15, 'alice', 'human', 'chatter', 'working', 'Alice', '[105]', '2026-11-01', '2026-11-01')`)
	putHubTerm(t, s, 20, 15, "alice", "studio-a", "2026-11-10", "", 2500, 0)
	tab := RegistryTabName("alice")
	putReportAccrual(t, s, "alice", "studio-a", tab, "2026-11-10", []PayoutPage{{"page-a", m("60")}}, nil, 0.25, 0, m("15"))
	putReportAccrual(t, s, "alice", "studio-a", tab, "2026-11-11", []PayoutPage{{"page-a", m("40")}}, nil, 0.25, 0, m("10"))
	rebuild(t, s, ctx, "2026-11-16T10:00:00+03:00")

	check := func(t *testing.T, payable, diff, reason string) {
		t.Helper()
		rep, err := Check(ctx, s.RO)
		if err != nil || len(rep.People) != 1 || rep.OK != (reason == "") {
			t.Fatalf("check: %+v %v", rep, err)
		}
		c := rep.People[0]
		if c.Person != "alice" || c.Payable != money.MustParse(payable) || c.OK != rep.OK || c.Reason != reason {
			t.Fatalf("payable: %+v", c)
		}
		if diff != "" && (c.Diff != money.MustParse(diff) || c.Sheet != 0 || c.Facts != money.MustParse("25") || len(rep.Mirror) != 0) {
			t.Fatalf("registry comparison: %+v, mirror %+v", c, rep.Mirror)
		}
	}
	check(t, "25", "0", "")
	payClearing(t, s, 1, "alice", "Alice", "5", now)
	check(t, "20", "0", "")

	adjust := func(amount string) {
		t.Helper()
		v := money.MustParse(amount)
		if _, err := ledger.Post(ctx, s.RW, ledger.Entry{EffectiveAt: "2026-11-16", Kind: "test", Author: "test",
			Lines: []ledger.Line{{Account: "payable:alice", Amount: -v}, {Account: "expense:other", Amount: v}}}, now); err != nil {
			t.Fatal(err)
		}
	}
	adjust("-2")
	execSQL(t, s, `INSERT INTO payable_clawbacks(person, entry_id, clawback_id, event_id, kind, date, report_date, tab_model, amount, paid, unpaid)
		VALUES ('alice', 1, 1, 1, 'deduct', '2026-11-16', '2026-11-10', 'studio-a', -2000000, 0, -2000000)`)
	check(t, "18", "0", "")
	adjust("0.000001")
	check(t, "18.000001", "0.000001", "долг расходится с неоплаченными днями книг на 0.000001 (реестр, вкладки нет)")
	adjust("-0.000001")

	const missing = "долг есть, вкладки нет"
	for _, tc := range []struct {
		name, kind, date, source, tab string
		unpaid                        int
	}{
		{"opening", "opening", "2026-11-10", SourceReports, tab, 1},
		{"sheet", "day", "2026-11-10", SourceSheet, tab, 1},
		{"before terms", "day", "2026-11-09", SourceReports, tab, 1},
		{"inactive source", "day", "2026-11-10", SourceFacts, tab, 1},
		{"other tab", "day", "2026-11-10", SourceReports, "old", 1},
		{"negative", "day", "2026-11-10", SourceReports, tab, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execSQL(t, s, `INSERT INTO payable_days(person,seq,kind,date,source,name,amount,paid,unpaid)
				VALUES ('alice',99,?,?,?,?,?,0,?)`, tc.kind, tc.date, tc.source, tc.tab, tc.unpaid, tc.unpaid)
			defer execSQL(t, s, `DELETE FROM payable_days WHERE person='alice' AND seq=99`)
			check(t, "18", "", missing)
		})
	}
	if err := SetTermsHubFrom(ctx, s.RW, "2026-11-08", now); err != nil {
		t.Fatal(err)
	}
	execSQL(t, s, `INSERT INTO payable_days(person,seq,kind,date,source,name,amount,paid,unpaid)
		VALUES ('alice',99,'day','2026-11-08',?,?,1,0,1)`, SourceReports, tab)
	check(t, "18", "", missing)
	execSQL(t, s, `UPDATE payable_days SET unpaid=0, paid=1 WHERE person='alice' AND seq=99`)
	check(t, "18", "0", "")
	id, _, err := ledger.AddEvent(ctx, s.RW, ledger.Event{Source: "test", SourceID: "day", Kind: "tab", Payload: "{}"}, now)
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, s, `INSERT INTO payroll_days(model,name,person,date,amount,worked,week,event_id)
		VALUES ('studio-a','old','alice','2026-11-10',1,1,'2026-11-09',?)`, id)
	check(t, "18", "", missing)
	execSQL(t, s, `UPDATE payroll_days SET amount=0 WHERE person='alice'`)
	if err := SetTermsHubFrom(ctx, s.RW, "", now); err != nil {
		t.Fatal(err)
	}
	check(t, "18", "", missing)
	if err := SetTermsHubFrom(ctx, s.RW, "2026-11-10", now); err != nil {
		t.Fatal(err)
	}
	execSQL(t, s, `UPDATE payable_days SET unpaid=0 WHERE person='alice'`)
	check(t, "18", "", missing)
}
