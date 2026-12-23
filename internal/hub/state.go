package hub

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/goslingmanagment/ledger/internal/auth"
	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/server"
	"github.com/goslingmanagment/ledger/internal/ts"
	"github.com/goslingmanagment/ledger/internal/version"
)

// GET /v1/state tells Hub when to read ledger again and whether ledger has caught up with Hub: instance and rev change
// when anything was committed to the database, by this process or another; the feeds say how far each is read and how far
// accrued. With wait it answers as soon as instance or rev is not the one asked with.

const (
	stateMaxWait = 25 * time.Second
	statePoll    = 250 * time.Millisecond
)

// StateAnswer is the answer of GET /v1/state.
type StateAnswer struct {
	OK       bool                 `json:"ok"`
	Instance string               `json:"instance"` // of this start of the process: another one — read everything again
	Rev      int64                `json:"rev"`
	Build    string               `json:"build"`
	At       string               `json:"at"`
	Feeds    map[string]FeedState `json:"feeds"`
	Accruals struct {
		RebuiltAt *string `json:"rebuiltAt"`
	} `json:"accruals"`
}

func init() {
	server.Register(func(s *server.Server) {
		s.Mux.Handle("GET /v1/state", auth.RequireSilent(s, auth.ScopePayouts, newStateDoor(s)))
	})
}

type stateDoor struct {
	s        *server.Server
	instance string
	revs     *revWatch
}

func newStateDoor(s *server.Server) *stateDoor {
	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails
	return &stateDoor{s: s, instance: hex.EncodeToString(id), revs: newRevWatch(s.Store)}
}

func (d *stateDoor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	wait, seen := 0, int64(-1)
	var err error
	if v := q.Get("wait"); v != "" {
		if wait, err = strconv.Atoi(v); err != nil || wait < 0 || time.Duration(wait)*time.Second > stateMaxWait {
			server.WriteError(w, http.StatusBadRequest, fmt.Sprintf("wait: секунды от 0 до %d", int(stateMaxWait.Seconds())))
			return
		}
	}
	if v := q.Get("rev"); v != "" {
		if seen, err = strconv.ParseInt(v, 10, 64); err != nil {
			server.WriteError(w, http.StatusBadRequest, "rev: нужно число из прошлого ответа")
			return
		}
	}
	// rev is read before the rest: what is committed in between moves it, and the next call brings it.
	rev, err := d.revs.now()
	if err == nil && wait > 0 && rev == seen && q.Get("instance") == d.instance {
		d.revs.wait(r.Context(), d.s.Stopping(), seen, time.Duration(wait)*time.Second)
		if r.Context().Err() != nil {
			return // the caller is gone
		}
		rev, err = d.revs.now()
	}
	ans := StateAnswer{OK: true, Instance: d.instance, Rev: rev, Build: version.Get()}
	if err == nil {
		err = d.read(r.Context(), &ans)
	}
	if err != nil {
		d.s.Log.Error("state", "err", err)
		server.WriteError(w, http.StatusServiceUnavailable, "состояние не прочитано: база недоступна, подробности в журнале")
		return
	}
	server.WriteJSON(w, http.StatusOK, ans)
}

// read fills the feeds and the time of the last rebuild from one snapshot.
func (d *stateDoor) read(ctx context.Context, ans *StateAnswer) error {
	tx, err := d.s.Store.RO.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := ts.Now()
	ans.At = ts.Format(now)
	if ans.Feeds, err = readFeeds(ctx, tx, now); err != nil {
		return err
	}
	at, err := textOf(ctx, tx, `SELECT COALESCE(MAX(applied_at), '') FROM hub_applied`)
	ans.Accruals.RebuiltAt = orNull(at)
	return err
}

// revWatch counts the commits to the database file by PRAGMA data_version, which SQLite changes on a connection when any
// other one — the writer of this process or another process — has committed. The number means something only on one and
// the same connection, so the watch keeps one of the read pool to itself. It opens no transaction: the WAL is not held.
//
// While somebody waits, one goroutine looks every statePoll for all of them; with nobody waiting only the calls look.
// Every commit counts, whatever it wrote: a wake for nothing is cheap, a change of money missed is not.
type revWatch struct {
	store *db.Store

	mu      sync.Mutex
	conn    *sql.Conn
	version int64         // data_version last seen on conn
	lost    bool          // a connection failed: what was committed since is not known
	rev     int64         // grows with every change of version seen
	moved   chan struct{} // closed when rev grows
	waiting int
	looking bool // the goroutine runs
	looks   int  // reads of data_version, for the tests
}

func newRevWatch(store *db.Store) *revWatch {
	return &revWatch{store: store, rev: 1, moved: make(chan struct{})}
}

// now looks at the database and returns rev.
func (w *revWatch) now() (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	err := w.look()
	return w.rev, err
}

// wait returns when rev is not seen, after d, when ctx ends or when the server stops.
func (w *revWatch) wait(ctx context.Context, stop <-chan struct{}, seen int64, d time.Duration) {
	w.mu.Lock()
	if w.rev != seen {
		w.mu.Unlock()
		return
	}
	moved := w.moved
	w.waiting++
	if !w.looking {
		w.looking = true
		go w.poll()
	}
	w.mu.Unlock()
	t := time.NewTimer(d)
	select {
	case <-moved:
	case <-t.C:
	case <-ctx.Done():
	case <-stop:
	}
	t.Stop()
	w.mu.Lock()
	w.waiting--
	w.mu.Unlock()
}

func (w *revWatch) poll() {
	t := time.NewTicker(statePoll)
	defer t.Stop()
	for range t.C {
		w.mu.Lock()
		if w.waiting == 0 {
			w.looking = false
			w.mu.Unlock()
			return
		}
		_ = w.look() // a failure is remembered in lost, and the call that ends the wait reports it
		w.mu.Unlock()
	}
}

// look reads data_version and moves rev; a connection that fails is opened anew at once. Called with mu held.
func (w *revWatch) look() error {
	// Not the caller's context: its end would look like a failed connection.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, fresh, err := w.dataVersion(ctx)
	if err != nil {
		if v, fresh, err = w.dataVersion(ctx); err != nil {
			return err
		}
	}
	// The first look of the process has nothing to compare with; after a lost connection the two numbers do not compare.
	if (fresh && w.lost) || (!fresh && v != w.version) {
		w.rev++
		close(w.moved)
		w.moved = make(chan struct{})
	}
	w.version, w.lost = v, false
	return nil
}

// dataVersion reads the pragma on the kept connection; fresh — on one just opened.
func (w *revWatch) dataVersion(ctx context.Context) (v int64, fresh bool, err error) {
	w.looks++
	if w.conn == nil {
		if w.conn, err = w.store.RO.Conn(ctx); err != nil {
			w.conn, w.lost = nil, true
			return 0, false, err
		}
		fresh = true
	}
	if err = w.conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&v); err != nil {
		_ = w.conn.Raw(func(any) error { return driver.ErrBadConn }) // closed, not given back to the readers
		_ = w.conn.Close()
		w.conn, w.lost = nil, true
	}
	return v, fresh, err
}
