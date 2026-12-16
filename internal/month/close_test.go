package month

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/db"
)

func TestBlockers(t *testing.T) {
	ok := []Check{{1, true, ""}, {3, true, ""}}
	m1 := parseT("2026-10-01T00:00:00+03:00")
	clear := Blockers(ok, Totals{}, parseT("2026-10-14T12:00:00+03:00"), m1, nil, true, nil, true)
	if len(clear) != 0 {
		t.Fatalf("nothing should block: %v", clear)
	}
	all := Blockers([]Check{{3, false, "k вне нормы"}}, Totals{Transit: 500}, parseT("2026-10-05T12:00:00+03:00"), m1,
		[]string{"п.1"}, true, []string{"приход"}, true)
	for _, want := range []string{"проверка 3", "до 8-го", "в пути без", "ночной бриф", "приходы Bybit"} {
		if !strings.Contains(strings.Join(all, "|"), want) {
			t.Errorf("no blocker %q in %v", want, all)
		}
	}
	unread := Blockers(ok, Totals{}, parseT("2026-10-14T12:00:00+03:00"), m1, nil, false, nil, false)
	if len(unread) != 2 {
		t.Fatalf("unreadable sources must block: %v", unread)
	}
}

func TestVerdict(t *testing.T) {
	if v := Verdict(6000, 3000, 0.55, nil); v != "проходит" {
		t.Fatal(v)
	}
	if v := Verdict(5000, 3000, 0.55, nil); v != "не проходит" {
		t.Fatal(v)
	}
	tr := 200.0
	if v := Verdict(5500, 3000, 0.55, &tr); v != "на грани" { // запас 45.45 < max(100, 200)
		t.Fatal(v)
	}
}

// The snapshot of a card compares equal to itself; any changed number is named; sheet cells changed
// after the close are overlaid and listed.
func TestCompareAndOverlay(t *testing.T) {
	g, rows := loadGolden(t)
	cv, err := BuildCover(goldenConfig(g), fakeSource{g}, rows, parseT(g.AsOf))
	if err != nil {
		t.Fatal(err)
	}
	card, err := BuildCard(cv, "2026-09", g.Tabs)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(card.Snapshot())
	diffs, err := CompareSnapshot(card, raw)
	if err != nil || len(diffs) != 0 {
		t.Fatalf("self compare: %v %v", diffs, err)
	}
	var s map[string]any
	json.Unmarshal(raw, &s)
	s["totals"].(map[string]any)["earned"] = 1.0
	s["decision"] = 2.0
	broken, _ := json.Marshal(s)
	diffs, err = CompareSnapshot(card, broken)
	if err != nil || len(diffs) != 2 {
		t.Fatalf("broken compare: %v %v", diffs, err)
	}
	tabs := []Tab{{Model: "Alfa", Name: "Пётр", Days: map[string]float64{"2026-09-03": 10, "2026-09-04": 12.5, "2026-08-31": 7}},
		{Model: "Beta", Name: "Новый", Days: map[string]float64{"2026-09-09": 5}}}
	over, changed := OverlayPayroll(tabs, map[string]map[string]float64{"Alfa/Пётр": {"2026-09-03": 10, "2026-09-04": 0, "2026-09-05": 3}}, "2026-09")
	if over[0].Days["2026-09-04"] != 0 || over[0].Days["2026-09-05"] != 3 || over[0].Days["2026-08-31"] != 7 || len(over[1].Days) != 0 || len(changed) != 3 {
		t.Fatalf("overlay %+v %v", over, changed)
	}
}

// A closed month is flagged by its own failed checks only: a transfer of a later month that carries none of its money
// failing its k says nothing of the month's figure.
func TestDriftReadsTheMonthsOwnChecks(t *testing.T) {
	g, rows := loadGolden(t)
	ctx := context.Background()
	s, err := db.Open(filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cv, err := BuildCover(goldenConfig(g), fakeSource{g}, rows, parseT(g.AsOf))
	if err != nil {
		t.Fatal(err)
	}
	byN := map[int]*Transfer{}
	for _, chain := range cv.Transfers {
		for _, tr := range chain {
			tr.Bad = nil
			byN[tr.N] = tr
		}
	}
	card, _ := BuildCard(cv, "2026-09", g.Tabs)
	snap, _ := json.Marshal(map[string]any{"month": "2026-09", "closed_at": "2026-10-14T19:00:00+03:00", "as_of": "2026-10-14T19:00:00+03:00",
		"decision": *card.Totals().Decision, "verdict": "проходит", "source": "test"})
	tx, _ := s.RW.BeginTx(ctx, nil)
	if _, err := ImportClose(ctx, tx, snap); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	drift := func() DriftRow {
		t.Helper()
		out, err := Drift(ctx, s.RO, cv, g.Tabs)
		if err != nil || len(out) != 1 {
			t.Fatalf("%v %v", out, err)
		}
		return out[0]
	}
	if err := Accept(ctx, s.RW, []DriftRow{drift()}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if r := drift(); r.Flag {
		t.Fatalf("an accepted month with clean checks is flagged: %+v", r)
	}
	// #34 is dated in October and carries only October money.
	late := byN[34]
	if late.Date[:7] != "2026-10" || late.ByMonth["2026-09"] != 0 {
		t.Fatalf("the golden transfer moved: %+v", late)
	}
	late.Bad = []string{"k 1.8000 вне 0.985–1.015"}
	if r := drift(); r.Flag || len(r.Failed) != 0 {
		t.Fatalf("a later month's transfer flags September: %+v", r)
	}
	if all := card.Checks(""); all[2].OK {
		t.Fatalf("the card's own checks still see every transfer: %+v", all[2])
	}
	late.ByMonth["2026-09"] = 0.5 // cents of September cannot move its figure
	if r := drift(); r.Flag {
		t.Fatalf("cents of September make a later transfer September's: %+v", r)
	}
	late.ByMonth["2026-09"] = 1.5
	if r := drift(); !r.Flag || len(r.Failed) != 1 || r.Failed[0] != "проверка 3" {
		t.Fatalf("a transfer carrying September money flags it: %+v", r)
	}
}

func TestDriftFlagsAndAccept(t *testing.T) {
	g, rows := loadGolden(t)
	ctx := context.Background()
	s, err := db.Open(filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cv, err := BuildCover(goldenConfig(g), fakeSource{g}, rows, parseT(g.AsOf))
	if err != nil {
		t.Fatal(err)
	}
	card, _ := BuildCard(cv, "2026-09", g.Tabs)
	dec := *card.Totals().Decision
	snap, _ := json.Marshal(map[string]any{"month": "2026-09", "closed_at": "2026-10-14T19:00:00+03:00", "as_of": "2026-10-14T19:00:00+03:00",
		"decision": dec - 150, "verdict": "проходит", "candidate": 100.0, "source": "test", "totals": map[string]any{"stuck": 0.0},
		"lines": []any{map[string]any{"model": "Alfa", "channel": "Fansly", "earned": 1.0}}})
	tx, _ := s.RW.BeginTx(ctx, nil)
	if _, err := ImportClose(ctx, tx, snap); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	rows2, err := Drift(ctx, s.RO, cv, g.Tabs)
	if err != nil || len(rows2) != 1 {
		t.Fatalf("%v %v", rows2, err)
	}
	if !rows2[0].Flag || rows2[0].Delta < 149 || rows2[0].Reason == "" {
		t.Fatalf("a $150 drift must be flagged: %+v", rows2[0])
	}
	if err := Accept(ctx, s.RW, rows2, time.Now()); err != nil {
		t.Fatal(err)
	}
	rows3, err := Drift(ctx, s.RO, cv, g.Tabs)
	if err != nil || rows3[0].Delta != 0 || rows3[0].Reported != rows3[0].Now {
		t.Fatalf("accepted figure still differs: %+v %v", rows3, err)
	}
	if _, err := s.RW.Exec(`UPDATE periods SET decision = 1`); err == nil {
		t.Fatal("closed month changed")
	}
}

func TestParsePlans(t *testing.T) {
	text := "# x\n### План оборота 2026-11\n\nтекст\n\n| Страница | $ в день | Было |\n|---|---:|---:|\n| alfa-1 | 470 | 439 |\n| beta-of | 12.5 | 1 |\n\nдальше\n"
	rows, err := ParsePlans(text)
	if err != nil || len(rows) != 2 || rows[1].Page != "beta-of" || rows[1].PerDay != 12.5 {
		t.Fatalf("%+v %v", rows, err)
	}
	if _, err := ParsePlans("### План оборота 2026-11\n| alfa-1 | много |\n"); err == nil {
		t.Fatal("broken plan accepted")
	}
	if _, err := ParsePlans("### План оборота 2026-11\n\nнет таблицы\n### Другое\n"); err == nil {
		t.Fatal("plan without rows accepted")
	}
}

func TestCloseRequiresOnlyThePayrollSourcesUsedInTheMonth(t *testing.T) {
	s := payrollMonthDB(t, "2026-11-15")
	monthSheet(t, s)
	monthExec(t, s, `UPDATE payroll_tabs SET status='error', error='Alice 17.25'`)
	ctx := t.Context()
	now := parseT(payrollCut)
	closeMonth := func(m string) string {
		t.Helper()
		tx, err := s.RW.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, stops, err := Close(ctx, tx, m, now, 10, now, "test")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(stops, " | ")
	}
	check := func(m string, sheet, cursor bool) {
		t.Helper()
		stops := closeMonth(m)
		if strings.Contains(stops, "проверка 6") != sheet || strings.Contains(stops, "таблица выплат Alpha") != sheet || strings.Contains(stops, "payroll:documents") != cursor {
			t.Fatalf("%s: %q", m, stops)
		}
	}
	check("2026-10", true, false)
	check("2026-11", true, true)
	check("2026-12", false, true)
	monthExec(t, s, `INSERT INTO cursors(name,value,updated_at) VALUES ('payroll:documents','1','2027-01-12T08:59:59+03:00')`)
	check("2026-12", false, true)
	monthExec(t, s, `UPDATE cursors SET updated_at='2027-01-12T09:00:00+03:00' WHERE name='payroll:documents'`)
	if stops := closeMonth("2026-12"); stops != "" {
		t.Fatalf("fresh payroll blocked: %s", stops)
	}
	for _, d := range []string{"2026-11-14", "2026-11-15", "2026-12-02", "2027-01-02"} {
		monthExec(t, s, `INSERT INTO payroll_pending_changes(person,model,name,date,posted_micros,new_micros,reason,noticed_at)
			VALUES ('bob','Alpha','Bob',?,10,11,'post_edited',?)`, d, payrollCut)
	}
	if stops := closeMonth("2026-11"); !strings.Contains(stops, "#2 bob 2026-11-15") || strings.Contains(stops, "#1 bob") || strings.Contains(stops, "#3 bob") {
		t.Fatalf("hybrid pending: %s", stops)
	}
	if stops := closeMonth("2026-12"); !strings.Contains(stops, "#3 bob 2026-12-02") || strings.Count(stops, "bob") != 1 {
		t.Fatalf("pending: %s", stops)
	}
	monthExec(t, s, `UPDATE settings SET value='' WHERE key='payroll_reports_from';
		UPDATE settings SET value='2026-11-15' WHERE key='payroll_facts_from'`)
	if stops := closeMonth("2026-12"); stops != "" {
		t.Fatalf("facts blocked by a report change: %s", stops)
	}
}
