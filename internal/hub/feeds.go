package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/goslingmanagment/ledger/internal/auth"
	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/server"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// The feeds of Hub the accruals follow, as GET /v1/state and POST /v1/hub/sync name them. Each registers beside its job
// (RegisterFeed), so this package reaches the lanes of payroll, reports and decisions, which import it, without importing
// them. The job and the nudge of Hub run one and the same pass (Feed.Pull).
//
// A feed has two marks. «Imported» is how far its mirror here goes. «Applied» is the mark the last rebuild of the debts
// took, written by payroll.Rebuild in its own transaction (hub_applied). A mark is an opaque string: the applied one is
// never the newer of the two, so «not equal» is «imported, not accrued yet».

// Names of the feeds (hub_applied.feed).
const (
	FeedTeam      = "team"
	FeedDecisions = "decisions"
	FeedSaleHomes = "saleHomes"
	FeedReports   = "reports"
	FeedPots      = "pots"
	FeedClawbacks = "clawbacks"
)

// feedOrder is the order a nudge reads the feeds in: a report is stored for a person the registry brought, a deduction
// is taken from a day a report booked.
var feedOrder = []string{FeedTeam, FeedDecisions, FeedSaleHomes, FeedReports, FeedPots, FeedClawbacks}

// Feed is one feed of Hub.
type Feed struct {
	Name string
	// Sync is a pass of the feed: what is new in Hub, and the recalculation that follows it.
	Sync func(ctx context.Context, store *db.Store, now time.Time) error
	// Mark is how far the mirror goes; "" — the feed was never read. It must change with every change of the mirror the
	// accruals may see, also one that did not move the cursor.
	Mark func(ctx context.Context, q ledger.Querier) (string, error)
	// Derived: the accruals read not the mirror but rows made from it in a later transaction, which says how far they go
	// (NoteTaken). Between the two a rebuild must not take the mirror's mark for its own.
	Derived bool
	// Status is how the reading of the feed stands.
	Status func(ctx context.Context, q ledger.Querier, now time.Time) (FeedStatus, error)

	mu      sync.Mutex
	running *pass // reads Hub now
	next    *pass // begins when running ends
}

// FeedStatus is how the reading of a feed stands: new, absent (Hub has no such feed yet), reading, ok or error. Problem
// is a sentence about why the mirror is not to be trusted as fresh and whole; "" — nothing is wrong.
type FeedStatus struct {
	State, LastOK, Problem string
}

// Reading is the last pass of a feed that keeps it as JSON in cursors, for its Status.
type Reading struct {
	OK, Absent    bool
	LastOK, Error string
	Held          int           // changes Hub holds back from ledger's key
	Stale         time.Duration // how old the last good read may be
}

// Status turns the last pass into the feed's status; nil — the feed was never read.
func (r *Reading) Status(now time.Time) FeedStatus {
	switch {
	case r == nil:
		return FeedStatus{State: "new", Problem: "лента ещё не читалась"}
	case r.Absent:
		return FeedStatus{State: "absent", LastOK: r.LastOK}
	case !r.OK:
		return FeedStatus{State: "error", LastOK: r.LastOK, Problem: r.Error}
	}
	st := FeedStatus{State: "ok", LastOK: r.LastOK}
	if t, err := ts.Parse(r.LastOK); err != nil || now.Sub(t) > r.Stale {
		st.Problem = "лента давно не читалась, последнее удачное чтение — " + r.LastOK
	} else if r.Held > 0 {
		st.Problem = fmt.Sprintf("хаб придержал изменений: %d", r.Held)
	}
	return st
}

var (
	feedsMu sync.Mutex
	feeds   = map[string]*Feed{}
)

// RegisterFeed adds a feed; its package calls it from init beside the feed's job and gives f.Job to server.Every.
func RegisterFeed(f *Feed) *Feed {
	feedsMu.Lock()
	defer feedsMu.Unlock()
	if !slices.Contains(feedOrder, f.Name) || feeds[f.Name] != nil {
		panic("hub.RegisterFeed: " + f.Name)
	}
	feeds[f.Name] = f
	return f
}

// registeredFeeds lists the feeds in the order they are read.
func registeredFeeds() []*Feed {
	feedsMu.Lock()
	defer feedsMu.Unlock()
	out := make([]*Feed, 0, len(feeds))
	for _, name := range feedOrder {
		if f := feeds[name]; f != nil {
			out = append(out, f)
		}
	}
	return out
}

// AfterFeed rebuilds the debts after a pass whose mark no rebuild has taken: the pass itself rebuilds only when it moved
// something the accruals of today's switches read. Set by internal/payroll.
var AfterFeed func(ctx context.Context, store *db.Store, now time.Time) error

// pass is one read of a feed. err is set before done closes.
type pass struct {
	done chan struct{}
	err  error
}

func (p *pass) wait(ctx context.Context) error {
	select {
	case <-p.done:
		return p.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Job is the scheduled read: a pass, or the outcome of the one that runs now.
func (f *Feed) Job(ctx context.Context, s *server.Server) error {
	f.mu.Lock()
	p := f.running
	f.mu.Unlock()
	if p != nil {
		return p.wait(ctx)
	}
	return f.Pull(ctx, s.Store)
}

// Pull reads the feed in a pass that begins after the call: the one that runs now may have asked Hub before the change
// the caller speaks of. One pass runs at a time, and everybody who comes during it shares the next.
func (f *Feed) Pull(ctx context.Context, store *db.Store) error {
	f.mu.Lock()
	if p := f.next; p != nil {
		f.mu.Unlock()
		return p.wait(ctx)
	}
	p := &pass{done: make(chan struct{}), err: errors.New("чтение ленты прервано")}
	before := f.running
	f.next = p
	f.mu.Unlock()
	defer close(p.done)
	if before != nil {
		select {
		case <-before.done:
		case <-ctx.Done():
			f.mu.Lock()
			f.next = nil
			f.mu.Unlock()
			p.err = ctx.Err()
			return p.err
		}
	}
	f.mu.Lock()
	f.next, f.running = nil, p
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running = nil
		f.mu.Unlock()
	}()
	p.err = f.read(ctx, store, ts.Now())
	return p.err
}

func (f *Feed) read(ctx context.Context, store *db.Store, now time.Time) error {
	if err := f.Sync(ctx, store, now); err != nil {
		return err
	}
	if AfterFeed == nil {
		return nil
	}
	imported, err := f.Mark(ctx, store.RO)
	if err != nil {
		return err
	}
	applied, err := f.applied(ctx, store.RO)
	if err != nil || imported == applied {
		return err
	}
	return AfterFeed(ctx, store, now)
}

// applied is the mark the last rebuild took; "" — none did.
func (f *Feed) applied(ctx context.Context, q ledger.Querier) (string, error) {
	return textOf(ctx, q, `SELECT applied FROM hub_applied WHERE feed = ?`, f.Name)
}

// takenCursor names the row of cursors that says how far the rows derived from the feed go.
func (f *Feed) takenCursor() string { return "hub:taken:" + f.Name }

// CursorMark is the mark of a feed whose mirror changes only together with its cursor.
func CursorMark(name string) func(context.Context, ledger.Querier) (string, error) {
	return func(ctx context.Context, q ledger.Querier) (string, error) {
		return textOf(ctx, q, `SELECT value FROM cursors WHERE name = ?`, name)
	}
}

// WriteMark is the mark of a feed whose mirror may change behind its cursor: the cursor, then «#» and when the mirror
// was last written (written — an SQL expression, NULL when it is empty).
func WriteMark(cursor, written string) func(context.Context, ledger.Querier) (string, error) {
	return func(ctx context.Context, q ledger.Querier) (string, error) {
		return textOf(ctx, q, `SELECT COALESCE((SELECT value FROM cursors WHERE name = ?), '') || COALESCE('#' || (`+written+`), '')`, cursor)
	}
}

func textOf(ctx context.Context, q ledger.Querier, query string, args ...any) (string, error) {
	var v string
	err := q.QueryRowContext(ctx, query, args...).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// NoteTaken records, in the transaction that derives rows from the mirror of a Derived feed, that they go as far as the
// mirror does now.
func NoteTaken(ctx context.Context, tx *sql.Tx, feed string, now time.Time) error {
	for _, f := range registeredFeeds() {
		if f.Name != feed {
			continue
		}
		mark, err := f.Mark(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO cursors(name, value, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
			WHERE cursors.value <> excluded.value`,
			f.takenCursor(), mark, ts.Format(now))
		return err
	}
	return fmt.Errorf("ленты %q нет", feed)
}

// TakenMarks says how far of each feed what the accruals read goes now.
func TakenMarks(ctx context.Context, q ledger.Querier) (map[string]string, error) {
	out := map[string]string{}
	for _, f := range registeredFeeds() {
		mark := f.Mark
		if f.Derived {
			mark = CursorMark(f.takenCursor())
		}
		v, err := mark(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("метка ленты %s: %w", f.Name, err)
		}
		out[f.Name] = v
	}
	return out, nil
}

// WriteApplied records the marks a rebuild of the debts took, in its transaction.
func WriteApplied(ctx context.Context, tx *sql.Tx, marks map[string]string, now time.Time) error {
	for feed, mark := range marks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO hub_applied(feed, applied, applied_at) VALUES (?, ?, ?)
			ON CONFLICT(feed) DO UPDATE SET applied = excluded.applied, applied_at = excluded.applied_at`, feed, mark, ts.Format(now)); err != nil {
			return err
		}
	}
	return nil
}

// FeedState is a feed in the answer of GET /v1/state.
type FeedState struct {
	ImportedHub *string `json:"importedHub"` // null — never read
	AppliedHub  *string `json:"appliedHub"`  // null — no rebuild took anything of it
	State       string  `json:"state"`
	LastOK      *string `json:"lastOk"`
	Problem     *string `json:"problem"`
}

// readFeeds reads the state of the feeds; q is one snapshot, or the applied mark could look newer than the imported.
func readFeeds(ctx context.Context, q ledger.Querier, now time.Time) (map[string]FeedState, error) {
	out := map[string]FeedState{}
	for _, f := range registeredFeeds() {
		st, err := f.Status(ctx, q, now)
		if err != nil {
			return nil, fmt.Errorf("лента %s: %w", f.Name, err)
		}
		imported, err := f.Mark(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("лента %s: %w", f.Name, err)
		}
		applied, err := f.applied(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("лента %s: %w", f.Name, err)
		}
		out[f.Name] = FeedState{ImportedHub: orNull(imported), AppliedHub: orNull(applied), State: st.State, LastOK: orNull(st.LastOK),
			Problem: orNull(st.Problem)}
	}
	return out, nil
}

func orNull(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func init() {
	server.Register(func(s *server.Server) {
		s.Mux.Handle("POST /v1/hub/sync", auth.RequireAny(s, []string{auth.ScopePayouts, auth.ScopeDecide}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Feeds []string `json:"feeds"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil {
				server.WriteError(w, http.StatusBadRequest, "нужен JSON {\"feeds\": […]}: "+err.Error())
				return
			}
			picked, err := pickFeeds(in.Feeds)
			if err != nil {
				server.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			// Hub's nudge gives up after a few seconds; its disconnect must not cancel a rebuild mid-transaction.
			ctx := context.WithoutCancel(r.Context())
			failed, texts := map[string]string{}, []string{}
			for _, f := range picked {
				if err := f.Pull(ctx, s.Store); err != nil {
					s.Log.Error("hub sync", "feed", f.Name, "key", auth.KeyName(ctx), "err", err)
					failed[f.Name] = err.Error()
					texts = append(texts, f.Name+": "+err.Error())
				}
			}
			if len(failed) > 0 {
				server.WriteJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": strings.Join(texts, "; "), "failed": failed})
				return
			}
			names := make([]string, 0, len(picked))
			for _, f := range picked {
				names = append(names, f.Name)
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "feeds": names})
		})))
	})
}

// pickFeeds finds the named feeds, each once, in the order they are read.
func pickFeeds(names []string) ([]*Feed, error) {
	known := registeredFeeds()
	var out []*Feed
	for _, f := range known {
		if slices.Contains(names, f.Name) {
			out = append(out, f)
		}
	}
	for _, name := range names {
		if !slices.ContainsFunc(known, func(f *Feed) bool { return f.Name == name }) {
			return nil, fmt.Errorf("ленты %q нет, есть: %s", name, strings.Join(feedOrder, ", "))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("feeds: назовите ленты — %s", strings.Join(feedOrder, ", "))
	}
	return out, nil
}
