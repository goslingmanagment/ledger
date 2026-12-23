package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/auth"
	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/server"
)

// homesHub serves the feed of sale homes: one home at place 1. Each request waits for release.
type homesHub struct {
	mu      sync.Mutex
	since   []string // of each request
	at, max int      // requests in flight, and the most there were
	started chan struct{}
	release chan struct{}
	down    bool
}

func newHomesHub(t *testing.T) *homesHub {
	t.Helper()
	h := &homesHub{started: make(chan struct{}, 100), release: make(chan struct{}, 100)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != SaleHomesPath {
			http.NotFound(w, r)
			return
		}
		since := r.URL.Query().Get("since")
		h.mu.Lock()
		h.since = append(h.since, since)
		h.at++
		h.max = max(h.max, h.at)
		down := h.down
		h.mu.Unlock()
		h.started <- struct{}{}
		<-h.release
		h.mu.Lock()
		h.at--
		h.mu.Unlock()
		if down {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		homes := ""
		if since == "" {
			homes = `{"seq":1,"at":"2026-12-08T09:00:00Z","op":"upsert","transactionId":51,"pageLabel":"demo-page","occurredAt":"2026-12-08T08:00:00Z",
				"netMills":7000,"saleKind":"tip","home":"nobody","reason":"no_holder","ruleVersion":"fixture","shares":[]}`
		}
		fmt.Fprintf(w, `{"homes":[%s],"held":[],"next":"1","more":false,"serverNow":"2026-12-08T09:00:00Z"}`, homes)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("LEDGER_HUB_BASE_URL", srv.URL)
	t.Setenv("LEDGER_HUB_AGENT_KEY", "k")
	return h
}

func (h *homesHub) seen() ([]string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.since), h.max
}

func feedNamed(name string) *Feed {
	for _, f := range registeredFeeds() {
		if f.Name == name {
			return f
		}
	}
	return nil
}

// waitFor waits until ok, with the feed's lock held.
func (f *Feed) waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		f.mu.Lock()
		done := ok()
		f.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

// The job that comes while a nudge reads takes its outcome: Hub is asked once.
func TestAJobDuringANudgeDoesNotReadTheFeedAgain(t *testing.T) {
	s := openTestStore(t)
	h := newHomesHub(t)
	f := feedNamed(FeedSaleHomes)
	srv := server.New(s, quiet, "test")
	var all sync.WaitGroup
	var nudge, job error
	all.Go(func() { nudge = f.Pull(t.Context(), s) })
	<-h.started
	called := make(chan struct{})
	all.Go(func() {
		close(called)
		job = f.Job(t.Context(), srv)
	})
	<-called
	time.Sleep(100 * time.Millisecond) // the job finds the nudge's pass
	close(h.release)
	all.Wait()
	if nudge != nil || job != nil {
		t.Fatal(nudge, job)
	}
	if since, _ := h.seen(); !slices.Equal(since, []string{""}) {
		t.Fatalf("Hub was asked from %q", since)
	}
}

// Nudges that come while the job reads may speak of a change it did not see: they share one more pass, which begins after
// the job's and asks only for what is new.
func TestNudgesDuringAJobShareOneMorePass(t *testing.T) {
	s := openTestStore(t)
	h := newHomesHub(t)
	f := feedNamed(FeedSaleHomes)
	mux, arrived := server.New(s, quiet, "test").Mux, make(chan struct{}, 5)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()
	token := issueKey(t, s, "hub-server", auth.ScopePayouts)
	var all sync.WaitGroup
	all.Go(func() {
		if err := f.Job(t.Context(), server.New(s, quiet, "test")); err != nil {
			t.Error(err)
		}
	})
	<-h.started
	for range 5 {
		all.Go(func() {
			if code, body := ask(t, t.Context(), "POST", srv.URL+"/v1/hub/sync", token, `{"feeds":["saleHomes"]}`, nil); code != http.StatusOK {
				t.Errorf("%d %s", code, body)
			}
		})
	}
	for range 5 {
		<-arrived
	}
	f.waitFor(t, "no nudge waits for the next pass", func() bool { return f.next != nil })
	time.Sleep(200 * time.Millisecond) // the other nudges join it
	close(h.release)
	all.Wait()
	since, most := h.seen()
	if !slices.Equal(since, []string{"", "1"}) || most != 1 {
		t.Fatalf("Hub was asked from %q, at most %d requests at once", since, most)
	}
	var homes int
	if err := s.RO.QueryRow(`SELECT count(*) FROM hub_sale_homes`).Scan(&homes); err != nil || homes != 1 {
		t.Fatalf("%d homes %v", homes, err)
	}
}

// A nudge whose caller is gone is read to its end; a waiter for the next pass that gives up leaves it to others.
func TestAPassOutlivesItsCallers(t *testing.T) {
	s := openTestStore(t)
	begun, release := make(chan struct{}, 10), make(chan struct{})
	passes := 0
	f := &Feed{Name: "demo", Sync: func(ctx context.Context, _ *db.Store, _ time.Time) error {
		passes++
		begun <- struct{}{}
		<-release
		return ctx.Err()
	}}
	first := make(chan error, 1)
	go func() { first <- f.Pull(context.Background(), s) }()
	<-begun
	gone, leave := context.WithCancel(t.Context())
	second := make(chan error, 1)
	go func() { second <- f.Pull(gone, s) }()
	f.waitFor(t, "the second caller does not wait", func() bool { return f.next != nil })
	leave()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Fatalf("the caller that left: %v", err)
	}
	third := make(chan error, 1)
	go func() { third <- f.Pull(context.Background(), s) }()
	f.waitFor(t, "the third caller does not wait", func() bool { return f.next != nil })
	close(release)
	if err := errors.Join(<-first, <-third); err != nil || passes != 2 {
		t.Fatalf("%d passes, %v", passes, err)
	}
}

func TestTheNudgeNamesItsFeedsAndTheirFailures(t *testing.T) {
	s := openTestStore(t)
	h := newHomesHub(t)
	srv := httptest.NewServer(server.New(s, quiet, "test").Mux)
	defer srv.Close()
	hubServer, owner := issueKey(t, s, "hub-server", auth.ScopePayouts), issueKey(t, s, "owner", auth.ScopeDecide)
	post := func(token, body string) (int, string) {
		t.Helper()
		return ask(t, t.Context(), "POST", srv.URL+"/v1/hub/sync", token, body, nil)
	}
	for _, body := range []string{``, `{}`, `{"feeds":[]}`, `{"feeds":["homes"]}`, `{"feeds":["saleHomes","homes"]}`, `{"feed":["saleHomes"]}`} {
		if code, answer := post(hubServer, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, code, answer)
		}
	}
	if code, _ := post(issueKey(t, s, "agent", auth.ScopeRead), `{"feeds":["saleHomes"]}`); code != http.StatusForbidden {
		t.Errorf("a key that only reads: %d", code)
	}
	if since, _ := h.seen(); len(since) != 0 {
		t.Fatalf("a refused nudge asked Hub: %q", since)
	}
	h.release <- struct{}{}
	if code, answer := post(owner, `{"feeds":["saleHomes","saleHomes"]}`); code != http.StatusOK || !strings.Contains(answer, `"feeds":["saleHomes"]`) {
		t.Fatalf("%d %s", code, answer)
	}
	// One feed fails (Hub has the pots' feed nowhere, saleHomes refuses the key): both are read, the failed is named.
	h.mu.Lock()
	h.down = true
	h.mu.Unlock()
	h.release <- struct{}{}
	code, answer := post(hubServer, `{"feeds":["pots","saleHomes"]}`)
	if code != http.StatusBadGateway || !strings.Contains(answer, `"failed":{"saleHomes":`) {
		t.Fatalf("%d %s", code, answer)
	}
	var pots string
	if err := s.RO.QueryRow(`SELECT state FROM hub_pot_sync`).Scan(&pots); err != nil || pots != "absent" {
		t.Fatalf("pots were not read beside the failure: %q %v", pots, err)
	}
	var ans StateAnswer
	ask(t, t.Context(), "GET", srv.URL+"/v1/state", hubServer, "", &ans)
	if f := ans.Feeds[FeedSaleHomes]; f.State != "error" || f.Problem == nil || f.LastOK == nil || f.ImportedHub == nil || *f.ImportedHub != "1" {
		t.Fatalf("the state after the failure: %+v", f)
	}
	if f := ans.Feeds[FeedPots]; f.State != "absent" || f.Problem != nil {
		t.Fatalf("a feed Hub does not have: %+v", f)
	}
}
