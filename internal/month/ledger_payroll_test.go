package month

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/goslingmanagment/ledger/internal/auth"
	"github.com/goslingmanagment/ledger/internal/client"
	"github.com/goslingmanagment/ledger/internal/config"
	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
	"github.com/goslingmanagment/ledger/internal/payroll"
	"github.com/goslingmanagment/ledger/internal/server"
)

const payrollCut = "2027-01-12T12:00:00+03:00"

func monthExec(t *testing.T, s *db.Store, query string, args ...any) {
	t.Helper()
	if _, err := s.RW.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// A proven, empty page keeps the card's only money in payroll.
func payrollMonthDB(t *testing.T, from string) *db.Store {
	t.Helper()
	s := monthDB(t)
	for k, v := range map[string]string{
		"models": "Alpha,Beta", "model_names": "{}", "share": "0.5", "hold_days": "3", "hold_types": "tip",
		"lookback_days": "5", "full_ledger_from": "2026-08-01", "k_norm_low": "0.9", "k_norm_high": "1.1",
		"guard_share": "0.4", "guard_step": "10", "hub_model_slugs": `{"alpha":"Alpha"}`,
		"fansly_payout_methods": "test", "tab_aliases": `{"A":"Alice"}`, payroll.SettingReportsFrom: from,
	} {
		monthExec(t, s, `INSERT INTO settings(key,value,updated_at) VALUES (?,?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v, payrollCut)
	}
	monthExec(t, s, `INSERT INTO routes(page_label,model,channel,rate,payee) VALUES ('studio-a','Alpha','Fansly','1','model');
		INSERT INTO hub_pages VALUES ('studio-a','fansly','alpha','Alpha','2026-08-01');
		INSERT INTO hub_exceptions(page_label,kind,at,created_at,source) VALUES ('studio-a','start','2026-08-01','2026-08-01','test');
		INSERT INTO people(slug,name,source,imported_at) VALUES ('alice','Alice','test','2026-08-01'),('bob','Bob','test','2026-08-01')`)
	for _, ds := range []string{"capabilities", "transactions", "payouts"} {
		page := "studio-a"
		if ds == "capabilities" {
			page = "*"
		}
		monthExec(t, s, `INSERT INTO hub_sync(page_label,dataset,status,window_from,window_to,checked_at)
			VALUES (?,?,'ok','2026-07-01',?,?)`, page, ds, payrollCut, payrollCut)
	}
	return s
}

func monthSheet(t *testing.T, s *db.Store) {
	t.Helper()
	monthExec(t, s, `INSERT INTO events(id,source,source_id,kind,received_at,payload) VALUES (1,'sheets','test','tab','2026-12-01','{}');
		INSERT INTO payroll_tables(model,status,fetched_at,event_id) VALUES ('Alpha','ok','2026-12-01',1);
		INSERT INTO payroll_tabs(model,name,person,status,fetched_at,event_id,notes)
			VALUES ('Alpha','Alice','alice','ok','2026-12-01',1,'["Alice sheet"]');
		INSERT INTO payroll_days(model,name,date,amount,worked,week,event_id) VALUES
			('Alpha','Alice','2026-08-17',1.125,1,'2026-08-17',1),
			('Alpha','Alice','2026-09-07',2.25,1,'2026-09-07',1),
			('Alpha','Alice','2026-10-12',3.75,1,'2026-10-12',1),
			('Alpha','Alice','2026-11-14',4.25,1,'2026-11-09',1),
			('Alpha','Alice','2026-11-15',99,1,'2026-11-09',1),
			('Alpha','Alice','2026-11-16',98,1,'2026-11-16',1)`)
}

func monthEntry(t *testing.T, s *db.Store, kind, key, person, day, at string, amount money.Micros) int64 {
	t.Helper()
	id, err := ledger.Post(t.Context(), s.RW, ledger.Entry{
		Kind: kind, SourceKey: key, EffectiveAt: day, Author: "test",
		Lines: []ledger.Line{{Account: "payable:" + person, Amount: -amount}, {Account: "expense:chatter_salary", Amount: amount, Memo: "Alpha"}},
	}, parseT(at))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func monthSalary(t *testing.T, s *db.Store, num int, day, name string) {
	t.Helper()
	_, _, err := ledger.PutDocument(t.Context(), s.RW, ledger.Document{Num: num, Date: day, Type: "expense",
		Category: "Чаттер зарплата", Model: "Alpha", Counterparty: name, Amount: "17.25", Currency: "USD",
		Status: "paid", Method: "test", Author: "test", Origin: "test"}, parseT(day))
	if err != nil {
		t.Fatal(err)
	}
}

func TestMonthsBeforePayrollSwitchAreByteIdentical(t *testing.T) {
	s := payrollMonthDB(t, "")
	monthSheet(t, s)
	monthSalary(t, s, 1, "2026-09-08", "A")
	cards := func() []byte {
		t.Helper()
		var out bytes.Buffer
		tabs, _, err := LoadTabs(t.Context(), s.RO)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range []string{"2026-08", "2026-09", "2026-10"} {
			snap, err := Show(t.Context(), s.RO, m, Inputs{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			snap["payroll"] = PayrollOf(tabs, m)
			if err := json.NewEncoder(&out).Encode(snap); err != nil {
				t.Fatal(err)
			}
		}
		return out.Bytes()
	}
	before := cards()
	monthExec(t, s, `UPDATE settings SET value='2026-11-01' WHERE key='payroll_reports_from'`)
	monthEntry(t, s, payroll.KindAccrual, "accrual:payroll:beta/реестр bob:2026-11-01#1:reports", "bob", "2026-11-01", "2026-11-02", 8_000_000)
	if after := cards(); !bytes.Equal(before, after) {
		t.Fatalf("earlier cards changed, including checks, text or payroll:\n%s\n%s", before, after)
	}
}

func TestHybridMonthUsesOnlyActivePostingsFromTheSwitchDay(t *testing.T) {
	s := payrollMonthDB(t, "2026-11-15")
	monthSheet(t, s)
	monthSalary(t, s, 1, "2026-11-20", "A")
	const day = "2026-11-15"
	post := func(key, at string, n money.Micros) int64 {
		return monthEntry(t, s, payroll.KindAccrual, "accrual:payroll:alpha/Alice:"+day+"#"+key+":reports", "alice", day, at, n)
	}
	monthEntry(t, s, payroll.KindAccrual, "accrual:payroll:Alpha/Alice:2026-11-14#1", "alice", "2026-11-14", day, 77_000_000)
	first := post("1", "2026-11-16", 7_000_000)
	if _, err := ledger.Reverse(t.Context(), s.RW, first, ledger.Reversal{Author: "test"}, parseT("2026-11-17")); err != nil {
		t.Fatal(err)
	}
	post("2", "2026-11-18", 100_000)
	post("3", "2026-11-18", 200_000)
	for _, kind := range []string{"document", "document:period", "clawback:payroll"} {
		monthEntry(t, s, kind, kind, "alice", day, "2026-11-19", -1_000_000)
	}
	for cut, want := range map[string]float64{"2026-11-15": 0, "2026-11-16": 7, "2026-11-17": 0, "2026-11-18": 0.3, "": 0.3} {
		if cut != "" {
			cut += "T00:00:00+03:00"
		}
		tabs, msg, err := LoadTabsAsOf(t.Context(), s.RO, cut)
		if err != nil || msg != "" || len(tabs) != 1 || tabs[0].Days[day] != want || tabs[0].Days["2026-11-14"] != 4.25 || slices.Contains(tabs[0].Worked, "2026-11-16") {
			t.Fatalf("cut %q: %+v %s %v", cut, tabs, msg, err)
		}
		if want != 0 && (len(tabs[0].Worked) != 5 || tabs[0].Worked[4] != day) {
			t.Fatalf("work days: %v", tabs[0].Worked)
		}
	}
	for cut, want := range map[string]float64{"2026-11-16T00:00:00+03:00": 11.25, "": 3.55} {
		got, err := Show(t.Context(), s.RO, "2026-11", Inputs{DocsAsOf: cut}, nil)
		if err != nil || got["decision"] != -want || got["expenses"].(map[string]any)["total"] != want {
			t.Fatalf("cut %q: %v %v", cut, got, err)
		}
	}
}

func TestRegistryPayrollWithoutSheetsThroughMonthAndWorkboard(t *testing.T) {
	ctx := t.Context()
	s := payrollMonthDB(t, "2026-12-01")
	now := parseT(payrollCut)
	monthEntry(t, s, payroll.KindAccrual, "accrual:payroll:alpha/реестр bob:2026-12-03#1:reports", "bob", "2026-12-03", "2026-12-04", 17_250_000)
	monthSalary(t, s, 1, "2026-12-05", "Bob")
	monthExec(t, s, `INSERT INTO cursors(name,value,updated_at) VALUES (?, '1', ?)`, payroll.DocsCursor, payrollCut)
	got, err := Show(ctx, s.RO, "2026-12", Inputs{}, nil)
	if err != nil || got["decision"] != -17.25 || got["expenses"].(map[string]any)["chat"].(*Ordered).Vals["Alpha"] != 17.25 {
		t.Fatalf("full card: %v %v", got, err)
	}
	refresh := func() {
		t.Helper()
		tx, err := s.RW.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := RefreshCards(ctx, tx, now, now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	srv := httptest.NewServer(server.New(s, slog.New(slog.NewTextHandler(io.Discard, nil)), "test").Mux)
	defer srv.Close()
	key := func(scope string) *client.Client {
		token, _, err := auth.Create(ctx, s.RW, "test-"+scope, []string{scope}, false, now)
		if err != nil {
			t.Fatal(err)
		}
		return client.New(config.Client{URL: srv.URL, Key: token})
	}
	var full struct {
		Checks   []Check
		Expenses struct {
			Chat  map[string]float64
			Notes []string
		}
	}
	if err := key(auth.ScopeRead).Do(ctx, http.MethodGet, "/v1/month/2026-12", nil, &full); err != nil || full.Expenses.Chat["Alpha"] != 17.25 || len(full.Expenses.Notes) == 0 {
		t.Fatalf("GET month: %+v %v", full, err)
	}
	if !slices.ContainsFunc(full.Checks, func(c Check) bool { return c.N == 6 && c.OK }) {
		t.Fatalf("checks: %+v", full.Checks)
	}
	hub := key(auth.ScopePayouts)
	workboard := func(status string) {
		t.Helper()
		var raw json.RawMessage
		if err := hub.Do(ctx, http.MethodGet, "/v1/payouts/month/2026-12", nil, &raw); err != nil {
			t.Fatal(err)
		}
		var card PayoutsMonth
		if err := json.Unmarshal(raw, &card); err != nil || card.Status != status || len(card.Notes) != 0 || (card.Reason == nil) != (status == MonthProven) {
			t.Fatalf("Workboard: %s %v", raw, err)
		}
		for _, private := range []string{"alice", "bob", "17.25", "17250000", "зарплата", "expenses", "decision"} {
			if strings.Contains(strings.ToLower(string(raw)), private) {
				t.Fatalf("private %q in %s", private, raw)
			}
		}
	}
	workboard(MonthProven)
	tx, err := s.RW.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, stop, err := Close(ctx, tx, "2026-12", now, 10, now, "test"); err != nil || len(stop) != 0 {
		t.Fatalf("close: %v %v", stop, err)
	}
	period, err := ledger.GetPeriod(ctx, tx, "2026-12")
	if err != nil || !bytes.Contains(period.Snapshot, []byte(`"Alpha/реестр bob":{"2026-12-03":17.25}`)) {
		t.Fatalf("close snapshot: %+v %v", period, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	monthSalary(t, s, 2, "2026-12-06", "Alice")
	refresh()
	workboard(MonthUnknown)
	var fail Fail
	if _, err := Show(ctx, s.RO, "2026-12", Inputs{}, nil); !errors.As(err, &fail) || !strings.Contains(err.Error(), "Alice") {
		t.Fatalf("missing day: %v", err)
	}
}

func TestOnlyLivePricedZeroDaysCanConfirmPayouts(t *testing.T) {
	for _, source := range []string{payroll.SourceReports, payroll.SourceFacts} {
		t.Run(source, func(t *testing.T) {
			s := payrollMonthDB(t, "2026-12-01")
			if source == payroll.SourceReports {
				monthExec(t, s, `INSERT INTO report_accruals(person,model,day,week,net_micros,amount_micros,computed_at) VALUES
					('alice','alpha','2026-12-07','2026-12-07',0,0,'2026-12-08'),
					('bob','alpha','2026-12-07','2026-12-07',0,NULL,'2026-12-08')`)
			} else {
				monthExec(t, s, `UPDATE settings SET value='' WHERE key='payroll_reports_from';
					UPDATE settings SET value='2026-12-01' WHERE key='payroll_facts_from';
					INSERT INTO fact_accruals(hub_user_id,username,person,model,page_label,day,week,kind,sales,net_micros,amount_micros) VALUES
					(1,'alice','alice','alpha','studio-a','2026-12-07','2026-12-07','sales',0,0,0),
					(2,'bob','bob','alpha','studio-a','2026-12-07','2026-12-07','sales',0,0,0),
					(2,'bob','bob','alpha','studio-b','2026-12-07','2026-12-07','sales',0,0,NULL)`)
			}
			tabs, _, err := LoadTabs(t.Context(), s.RO)
			if err != nil || len(tabs) != 1 || tabs[0].Person != "alice" || tabs[0].Name != payroll.RegistryTabName("alice") || !slices.Equal(tabs[0].Worked, []string{"2026-12-07"}) || len(PayrollOf(tabs, "2026-12")) != 0 {
				t.Fatalf("zero day: %+v %v", tabs, err)
			}
			monthSalary(t, s, 1, "2026-12-08", "A")
			if card, err := Show(t.Context(), s.RO, "2026-12", Inputs{}, nil); err != nil || card["decision"] != 0.0 {
				t.Fatalf("priced zero: %+v %v", card, err)
			}
			var fail Fail
			if _, err := Show(t.Context(), s.RO, "2026-12", Inputs{DocsAsOf: payrollCut}, nil); !errors.As(err, &fail) {
				t.Fatalf("historical read used a live zero: %v", err)
			}
			monthSalary(t, s, 2, "2026-12-08", "Bob")
			if _, err := Show(t.Context(), s.RO, "2026-12", Inputs{}, nil); !errors.As(err, &fail) || !strings.Contains(err.Error(), "Bob") {
				t.Fatalf("unpriced day accepted: %v", err)
			}
		})
	}
}

func TestMonthPayoutMatchesThePersonAcrossTheSwitchAndTabReuse(t *testing.T) {
	s := payrollMonthDB(t, "2026-11-15")
	monthSheet(t, s)
	// A pot share accrues without a shift. The tab name now belongs to another person.
	monthExec(t, s, `INSERT INTO report_accruals(person,model,day,week,net_micros,pot_micros,amount_micros,computed_at)
		VALUES ('bob','alpha','2026-12-07','2026-12-07',0,3000000,3000000,'2026-12-08')`)
	monthEntry(t, s, payroll.KindAccrual, "accrual:payroll:alpha/Alice:2026-12-07#1:reports", "bob", "2026-12-07", "2026-12-08", 3_000_000)
	monthSalary(t, s, 1, "2026-12-09", "Bob")
	monthSalary(t, s, 2, "2026-12-09", "A") // Previous month's sheet day.
	cv, tabs, _, err := PrepareCover(t.Context(), s.RO, Inputs{})
	if err != nil || len(tabs) != 2 || tabs[0].Person != "alice" || tabs[1].Person != "bob" || !tabs[1].ledgerOnly {
		t.Fatalf("tabs: %+v %v", tabs, err)
	}
	card, err := BuildCard(cv, "2026-12", tabs)
	if err != nil || card.Exp.Total != 3 || strings.Contains(strings.Join(card.Exp.Notes, " "), "Alice sheet") {
		t.Fatalf("card: %+v %v", card, err)
	}
	var fail Fail
	if _, err := BuildCard(cv, "2026-12", tabs[1:]); !errors.As(err, &fail) {
		t.Fatalf("tab name matched the wrong person: %v", err)
	}
	cv.Ledger[0].Model = "Beta"
	if _, err := BuildCard(cv, "2026-12", tabs); !errors.As(err, &fail) {
		t.Fatalf("person matched the wrong model: %v", err)
	}
}

func TestPayrollChecksRejectMalformedAccrualKeys(t *testing.T) {
	s := payrollMonthDB(t, "2026-12-01")
	monthEntry(t, s, payroll.KindAccrual, "broken", "bob", "2026-12-03", "2026-12-04", 10)
	if _, _, err := LoadTabs(t.Context(), s.RO); err == nil {
		t.Fatal("bad accrual key silently skipped")
	}
}

func TestMonthResolverIsLazy(t *testing.T) {
	s := payrollMonthDB(t, "2026-12-01")
	monthSheet(t, s)
	monthSalary(t, s, 1, "2026-09-10", "Alice")
	monthExec(t, s, `UPDATE settings SET value='broken' WHERE key='tab_aliases'`)
	for _, m := range []string{"2026-09", "2026-12"} {
		if _, err := Show(t.Context(), s.RO, m, Inputs{}, nil); err != nil {
			t.Fatalf("%s without a registry lookup: %v", m, err)
		}
	}
	monthSalary(t, s, 2, "2026-12-09", "Bob")
	var fail Fail
	if _, err := Show(t.Context(), s.RO, "2026-12", Inputs{}, nil); !errors.As(err, &fail) || !strings.Contains(err.Error(), "tab_aliases") {
		t.Fatalf("resolver: %v", err)
	}
}
