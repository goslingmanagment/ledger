package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/db"
)

func openTestStore(t *testing.T) *db.Store {
	t.Helper()
	s, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSyncClawbacksLifecycle(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.FixedZone("MSK", 3*3600))

	status := http.StatusNotFound
	etag := `"rev-1"`
	var payload ClawbacksSnapshot
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ReversalDeductionsPath {
			http.NotFound(w, r)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		if r.Header.Get("If-None-Match") == etag {
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Key: "k"}, nil)
	c.Sleep = func(context.Context, time.Duration) error { return nil }

	var afterCalls int
	prevAfter := AfterClawbacks
	AfterClawbacks = func(ctx context.Context, s *db.Store, at time.Time) error {
		afterCalls++
		st, err := ReadClawbacksStatus(ctx, s.RO)
		if err != nil {
			return err
		}
		st.AppliedRev = st.Rev
		return writeTx(ctx, s, func(tx *sql.Tx) error { return WriteClawbacksStatus(ctx, tx, st, at) })
	}
	t.Cleanup(func() { AfterClawbacks = prevAfter })

	// 1. Initial 404 → absent, zero error, inactive.
	st, err := SyncClawbacks(ctx, store, c, now)
	if err != nil {
		t.Fatalf("initial 404 err = %v", err)
	}
	if st.State != "absent" || st.Active() || st.Problem(now) != "" {
		t.Fatalf("unexpected absent status: %+v", st)
	}

	// 2. First 200 snapshot.
	status = http.StatusOK
	payload = ClawbacksSnapshot{
		Rev:       5,
		HeldPages: []string{},
		Deductions: []ReversalDeduction{
			{
				ID: 101, ReversalID: 11, ReversalKind: "chargeback", Platform: "onlyfans",
				TransactionID: 9001, PageLabel: "page-a", ModelSlug: "model-a",
				Target: "person", Person: "alfa", ReportDate: "2026-12-05",
				BaseMills: 80_000, CountedBaseMills: 80_000, State: "active",
				FanName: "FanAlpha", DecidedAt: "2026-12-08T09:00:00Z",
			},
			{
				ID: 102, ReversalID: 12, ReversalKind: "chargeback", Platform: "onlyfans",
				TransactionID: 9002, PageLabel: "page-a", ModelSlug: "model-a",
				Target: "agency", BaseMills: 0, CountedBaseMills: 0, State: "active",
				FanName: "", DecidedAt: "2026-12-08T09:01:00Z",
			},
		},
		Pending: []ReversalDeductionPending{
			{
				ReversalID: 13, TransactionID: 9003, PageLabel: "page-a", ModelSlug: "model-a",
				Person: "bravo", ReportDate: "2026-12-05", CountedBaseMills: 40_000, Since: "2026-12-08T09:02:00Z",
			},
		},
		ServerNow: "2026-12-08T09:03:00Z",
	}
	st, err = SyncClawbacks(ctx, store, c, now)
	if err != nil {
		t.Fatalf("first 200 err = %v", err)
	}
	if st.State != "ok" || !st.Active() || st.Rev != 5 || st.AppliedRev != 5 || len(st.Pending) != 1 || afterCalls != 1 {
		t.Fatalf("unexpected ok status: %+v afterCalls=%d", st, afterCalls)
	}
	if prob := st.Problem(now.Add(5 * time.Minute)); prob != "" {
		t.Fatalf("unexpected problem while fresh: %s", prob)
	}
	if prob := st.Problem(now.Add(15 * time.Minute)); prob == "" {
		t.Fatalf("expected stale problem after 15m")
	}

	// 3. 304 Not Modified refreshes LastOK without calling AfterClawbacks again.
	st, err = SyncClawbacks(ctx, store, c, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("304 err = %v", err)
	}
	if afterCalls != 1 || st.Problem(now.Add(5*time.Minute)) != "" {
		t.Fatalf("304 unexpected: %+v afterCalls=%d", st, afterCalls)
	}

	// 4. Subsequent 200 with fan erased and row 101 removed → 101 cancelled, heldPages surfaces problem.
	etag = `"rev-2"`
	payload = ClawbacksSnapshot{
		Rev:        6,
		HeldPages:  []string{},
		Deductions: []ReversalDeduction{payload.Deductions[1]},
		Pending:    []ReversalDeductionPending{},
		ServerNow:  "2026-12-08T09:06:00Z",
	}
	st, err = SyncClawbacks(ctx, store, c, now.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("second 200 err = %v", err)
	}
	var state101 string
	if err := store.RO.QueryRowContext(ctx, `SELECT state FROM hub_clawbacks WHERE id = 101`).Scan(&state101); err != nil || state101 != "cancelled" {
		t.Fatalf("expected row 101 cancelled, got %q err=%v", state101, err)
	}

	// 5. 404 AFTER previous ok is an error, not absent.
	status = http.StatusNotFound
	st, err = SyncClawbacks(ctx, store, c, now.Add(5*time.Minute))
	if err == nil || st.State != "error" || st.Problem(now.Add(5*time.Minute)) == "" {
		t.Fatalf("expected error on 404 after ok, got st=%+v err=%v", st, err)
	}
}

// A snapshot whose rebuild failed stays a problem (appliedRev behind rev) until a later sync applies it.
func TestClawbacksProblemWhileRebuildLags(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.FixedZone("MSK", 3*3600))

	etag := `"rev-1"`
	payload := ClawbacksSnapshot{Rev: 1, HeldPages: []string{}, Deductions: []ReversalDeduction{}, Pending: []ReversalDeductionPending{},
		ServerNow: "2026-12-08T09:00:00Z"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, Key: "k"}, nil)
	c.Sleep = func(context.Context, time.Duration) error { return nil }

	var failRebuild bool
	prevAfter := AfterClawbacks
	AfterClawbacks = func(ctx context.Context, s *db.Store, at time.Time) error {
		if failRebuild {
			return errors.New("rebuild failed")
		}
		st, err := ReadClawbacksStatus(ctx, s.RO)
		if err != nil {
			return err
		}
		st.AppliedRev = st.Rev
		return writeTx(ctx, s, func(tx *sql.Tx) error { return WriteClawbacksStatus(ctx, tx, st, at) })
	}
	t.Cleanup(func() { AfterClawbacks = prevAfter })

	if st, err := SyncClawbacks(ctx, store, c, now); err != nil || st.AppliedRev != 1 || st.Problem(now) != "" {
		t.Fatalf("first sync: %+v err=%v", st, err)
	}

	// Rev 2 arrives, the rebuild fails: the mirror has rev 2, the books rev 1.
	etag = `"rev-2"`
	payload.Rev = 2
	failRebuild = true
	if _, err := SyncClawbacks(ctx, store, c, now.Add(time.Minute)); err == nil {
		t.Fatal("a failed rebuild must fail the sync")
	}
	st, err := ReadClawbacksStatus(ctx, store.RO)
	if err != nil {
		t.Fatal(err)
	}
	if st.Rev != 2 || st.AppliedRev != 1 {
		t.Fatalf("after failed rebuild: %+v", st)
	}
	if prob := st.Problem(now.Add(time.Minute)); !strings.Contains(prob, "rev 1 из 2") {
		t.Fatalf("problem while the books lag = %q", prob)
	}

	// The next tick gets 304 and retries the rebuild: once it succeeds, no problem.
	failRebuild = false
	st, err = SyncClawbacks(ctx, store, c, now.Add(2*time.Minute))
	if err != nil || st.AppliedRev != 2 {
		t.Fatalf("retry: %+v err=%v", st, err)
	}
	if prob := st.Problem(now.Add(2 * time.Minute)); prob != "" {
		t.Fatalf("problem after the rebuild caught up: %q", prob)
	}
}
