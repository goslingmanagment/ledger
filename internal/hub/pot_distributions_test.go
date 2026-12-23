package hub

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/db"
)

// AfterPots runs after the commit of a full read with changes not yet accrued, and only then.
func TestAfterPotsRunsOnlyWhenDirty(t *testing.T) {
	store := openTestStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.FixedZone("MSK", 3*3600))
	const empty = `{"changes":[],"held":[],"next":"0","more":false,"serverNow":"2026-12-08T09:00:00Z"}`
	const change = `{"changes":[{"seq":1,"change":"posted","at":"2026-12-08T09:00:00Z","distribution":{"id":7,
		"pot":{"code":"demo-pool","name":"Demo","modelSlug":"demo-model"},"day":"2026-12-07",
		"formula":{"kind":"equal","params":{}},"baseMills":1000,
		"inflows":[{"transactionId":1,"pageLabel":"demo-page","baseMills":1000}],
		"lines":[{"personCode":"demo-person","baseMills":1000}]}}],"held":[],"next":"1","more":true,"serverNow":"2026-12-08T09:00:00Z"}`
	const head = `{"changes":[],"held":[],"next":"1","more":false,"serverNow":"2026-12-08T09:00:00Z"}`

	var pages []string // "" answers 404
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(pages) == 0 {
			t.Error("extra request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		p := pages[0]
		pages = pages[1:]
		if p == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		io.WriteString(w, p)
	}))
	defer srv.Close()
	client := NewClient(Config{BaseURL: srv.URL, Key: "k"}, nil)

	calls := 0
	var cancelRead context.CancelFunc
	var fail error
	prev := AfterPots
	t.Cleanup(func() { AfterPots = prev })
	AfterPots = func(ctx context.Context, s *db.Store, _ time.Time) error {
		calls++
		// The page is committed: another connection sees it, and the writer is free.
		var rows int
		if err := s.RO.QueryRowContext(ctx, `SELECT count(*) FROM hub_pot_distributions`).Scan(&rows); err != nil || rows != 1 {
			t.Errorf("distributions seen by AfterPots: %d %v", rows, err)
		}
		if _, err := s.RW.ExecContext(ctx, `UPDATE hub_pot_sync SET dirty=0`); err != nil {
			t.Error(err)
		}
		if fail != nil {
			cancelRead()
		}
		return fail
	}
	step := func(name string, at time.Time, wantCalls int, wantDirty, wantErr bool, answers ...string) {
		t.Helper()
		calls, pages = 0, answers
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelRead = cancel
		_, err := SyncPotDistributions(ctx, store, client, at)
		if (err != nil) != wantErr {
			t.Fatalf("%s: err = %v", name, err)
		}
		st, err := ReadPotStatus(context.Background(), store.RO)
		if err != nil {
			t.Fatal(err)
		}
		if calls != wantCalls || st.Dirty != wantDirty || len(pages) != 0 {
			t.Fatalf("%s: calls %d, dirty %v, unread pages %d; want calls %d, dirty %v", name, calls, st.Dirty, len(pages), wantCalls, wantDirty)
		}
	}

	step("shadow read", now, 0, false, false, empty)
	if _, err := store.RW.Exec(`UPDATE settings SET value='2026-12-01' WHERE key='pot_shares_hub_from'`); err != nil {
		t.Fatal(err)
	}
	step("no changes", now, 0, false, false, empty)
	step("changes, then the feed fails", now, 0, true, true, change, "")
	fail = errors.New("rebuild failed")
	step("failed rebuild that had cleared the flag and lost its context", now, 1, true, true, head)
	fail = nil
	step("retry on the next clean read", now, 1, false, false, head)
	step("no changes again", now, 0, false, false, head)
	step("back from a stale feed", now.Add(2*time.Hour), 1, false, false, head)
}
