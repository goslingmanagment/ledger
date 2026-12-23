package accruals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/auth"
	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/hub"
	"github.com/goslingmanagment/ledger/internal/payroll"
	"github.com/goslingmanagment/ledger/internal/server"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// marksOf renders a feed's marks as GET /v1/state gives them: «imported applied».
func marksOf(t *testing.T, srv *httptest.Server, key, feed string) string {
	t.Helper()
	code, body := callKey(t, srv, "GET", "/v1/state", key, "")
	var ans hub.StateAnswer
	if err := json.Unmarshal([]byte(body), &ans); code != http.StatusOK || err != nil {
		t.Fatalf("%d %s %v", code, body, err)
	}
	return dash(ans.Feeds[feed].ImportedHub) + " " + dash(ans.Feeds[feed].AppliedHub)
}

func dash(v *string) string {
	if v == nil {
		return "-"
	}
	return *v
}

func callKey(t *testing.T, srv *httptest.Server, method, path, key, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// marksStand is ledger beside a Hub whose sale homes and registry the test moves; the clock stands at switchNow.
func marksStand(t *testing.T, s *db.Store, homes *int, people func() []map[string]any) (*httptest.Server, string) {
	t.Helper()
	agencyHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case hub.SaleHomesPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"homes": []any{}, "held": []any{}, "next": strconv.Itoa(*homes), "more": false, "serverNow": switchNow})
		case hub.PeoplePath:
			_ = json.NewEncoder(w).Encode(map[string]any{"people": people(), "payTermsIncluded": true, "keyGrantExcludedPages": 0,
				"serverNow": "2026-11-17T09:00:00.000Z"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(agencyHub.Close)
	t.Setenv("LEDGER_HUB_BASE_URL", agencyHub.URL)
	t.Setenv("LEDGER_HUB_AGENT_KEY", "k")
	ts.Now = func() time.Time { return switchNow }
	t.Cleanup(func() { ts.Now = time.Now })
	key, _, err := auth.Create(t.Context(), s.RW, "hub-server", []string{auth.ScopePayouts}, false, switchNow)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.New(s, slog.New(slog.NewTextHandler(io.Discard, nil)), "test").Mux)
	t.Cleanup(srv.Close)
	return srv, key
}

// The applied mark says «these debts have it»: it moves with the commit of a rebuild and only with it.
func TestTheAppliedMarkMovesOnlyWithTheRebuildsCommit(t *testing.T) {
	s, ctx := switchWeek(t)
	homes := 7
	srv, key := marksStand(t, s, &homes, nil)
	nudge := func(want int) {
		t.Helper()
		if code, body := callKey(t, srv, "POST", "/v1/hub/sync", key, `{"feeds":["saleHomes"]}`); code != want {
			t.Fatalf("%d %s, want %d", code, body, want)
		}
	}
	expect := func(what, want string) {
		t.Helper()
		if got := marksOf(t, srv, key, hub.FeedSaleHomes); got != want {
			t.Fatalf("%s: imported and applied %q, want %q", what, got, want)
		}
	}
	expect("before the feed was read", "- -")
	nudge(http.StatusOK)
	expect("after a nudge", "7 7")

	// The rebuild fails after it took the marks and before it commits: the page of the feed stays, the mark does not move.
	homes = 8
	refresh := payroll.Refresh
	defer func() { payroll.Refresh = refresh }()
	payroll.Refresh = func(context.Context, *sql.Tx, time.Time) error { return errors.New("fixture") }
	nudge(http.StatusBadGateway)
	expect("after a failed rebuild", "8 7")
	payroll.Refresh = refresh
	exec(t, s, `CREATE TRIGGER reject_applied BEFORE UPDATE ON hub_applied BEGIN SELECT RAISE(ABORT, 'fixture'); END`)
	before := books(t, s)
	nudge(http.StatusBadGateway)
	expect("after a rebuild rolled back at its end", "8 7")
	if after := books(t, s); after != before {
		t.Fatalf("the rebuild left postings:\n%s\nwas\n%s", after, before)
	}
	exec(t, s, `DROP TRIGGER reject_applied`)
	nudge(http.StatusOK) // nothing new in Hub: the debts still catch up
	expect("after the next pass", "8 8")

	// A page is stored and the facts are not made from it yet: a rebuild between the two did not see it.
	exec(t, s, `UPDATE cursors SET value = '9' WHERE name = 'hub:sale_homes'`)
	if _, err := payroll.Rebuild(ctx, s, switchNow); err != nil {
		t.Fatal(err)
	}
	expect("a rebuild before the facts", "9 8")
	if _, err := Rebuild(ctx, s, switchNow); err != nil {
		t.Fatal(err)
	}
	if _, err := payroll.Rebuild(ctx, s, switchNow); err != nil {
		t.Fatal(err)
	}
	expect("a rebuild after the facts", "9 9")
}

// A card edited in Hub reaches the debts with one nudge, also when the edit was committed late and lies behind the
// cursor of the registry.
func TestANudgeOfTheTeamBringsTheTermsAndTheDebts(t *testing.T) {
	s, ctx := termsWeek(t)
	setTerms(t, s, ctx, "2026-11-09")
	r := loadRegistry(t)
	homes := 0
	srv, key := marksStand(t, s, &homes, func() []map[string]any { return r.Answer.People })
	accrued := func() string {
		return rows(t, s, `SELECT person, date, amount FROM payable_days ORDER BY person, date`)
	}
	nudge := func() string {
		t.Helper()
		if code, body := callKey(t, srv, "POST", "/v1/hub/sync", key, `{"feeds":["team"]}`); code != http.StatusOK {
			t.Fatalf("%d %s", code, body)
		}
		marks := strings.Fields(marksOf(t, srv, key, hub.FeedTeam))
		if len(marks) != 2 || marks[0] != marks[1] || marks[0] == "-" {
			t.Fatalf("imported and applied: %q", marks)
		}
		return marks[0]
	}
	first := nudge()
	before := accrued()
	ts.Now = func() time.Time { return switchNow.Add(time.Minute) }
	late := r.person("alfa")["updatedAt"].(string)
	r.change("alfa", late, term(900, "2026-11-01", "", 3000, 0))
	second := nudge()
	if second == first {
		t.Fatalf("the mark did not move with the terms: %s", second)
	}
	if strings.Split(second, "#")[0] != strings.Split(first, "#")[0] {
		t.Fatalf("the cursor moved: %s, was %s", second, first)
	}
	if after := accrued(); after == before {
		t.Fatalf("the debts did not follow the card:\n%s", after)
	}
}
