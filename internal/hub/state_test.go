package hub

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/auth"
	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/server"
	"github.com/goslingmanagment/ledger/internal/ts"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func commit(t *testing.T, s *db.Store, name string) {
	t.Helper()
	if _, err := s.RW.Exec(`INSERT INTO cursors(name, value, updated_at) VALUES (?, 'x', 'now')`, name); err != nil {
		t.Fatal(err)
	}
}

func issueKey(t *testing.T, s *db.Store, name, scope string) string {
	t.Helper()
	token, _, err := auth.Create(t.Context(), s.RW, name, []string{scope}, false, ts.Now())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// ask calls the server and decodes its answer into out.
func ask(t *testing.T, ctx context.Context, method, url, token, body string, out any) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	return resp.StatusCode, string(raw)
}

func TestRevGrowsWithEveryCommitWhoeverMadeIt(t *testing.T) {
	s := openTestStore(t)
	w := newRevWatch(s)
	now := func() int64 {
		t.Helper()
		rev, err := w.now()
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	first := now()
	if again := now(); again != first {
		t.Fatalf("rev moved by itself: %d → %d", first, again)
	}
	commit(t, s, "own writer")
	second := now()
	if second <= first {
		t.Fatalf("a commit of the writer of this process: rev %d → %d", first, second)
	}
	// Another process is, to SQLite, another connection to the file.
	other, err := db.Open(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	commit(t, other, "another process")
	third := now()
	if third <= second {
		t.Fatalf("a commit of another process: rev %d → %d", second, third)
	}
	tx, err := s.RW.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM cursors`); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	if got := now(); got != third {
		t.Fatalf("a rollback moved rev: %d → %d", third, got)
	}
	// The kept connection fails: what was committed since is not known, so rev moves, once.
	w.conn.Close()
	fourth := now()
	if fourth != third+1 || now() != fourth {
		t.Fatalf("a lost connection: rev %d → %d", third, fourth)
	}
	commit(t, s, "after the new connection")
	if got := now(); got <= fourth {
		t.Fatalf("a commit after the connection was opened anew: rev %d → %d", fourth, got)
	}
}

func TestOnePollerServesEveryWaiter(t *testing.T) {
	s := openTestStore(t)
	w := newRevWatch(s)
	seen, err := w.now()
	if err != nil {
		t.Fatal(err)
	}
	const waiters = 50
	var all sync.WaitGroup
	start := time.Now()
	for range waiters {
		all.Go(func() { w.wait(t.Context(), nil, seen, 20*time.Second) })
	}
	time.Sleep(5 * statePoll)
	commit(t, s, "news")
	all.Wait()
	took := time.Since(start)
	if took > 10*time.Second {
		t.Fatalf("the waiters were not woken: %s", took)
	}
	w.mu.Lock()
	looks := w.looks
	w.mu.Unlock()
	if most := int(took/statePoll) + 3; looks > most {
		t.Fatalf("%d looks at the database for %d waiters in %s, want at most %d", looks, waiters, took, most)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		w.mu.Lock()
		looking := w.looking
		w.mu.Unlock()
		if !looking {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the poller outlived its waiters")
		}
	}
}

func TestStateAnswersAtOnceOrWaits(t *testing.T) {
	s := openTestStore(t)
	token := issueKey(t, s, "hub-server", auth.ScopePayouts)
	srv := httptest.NewServer(server.New(s, quiet, "test").Mux)
	defer srv.Close()
	state := func(instance string, rev int64, wait int) (StateAnswer, time.Duration) {
		t.Helper()
		var ans StateAnswer
		start := time.Now()
		url := srv.URL + "/v1/state?instance=" + instance + "&rev=" + strconv.FormatInt(rev, 10) + "&wait=" + strconv.Itoa(wait)
		if code, body := ask(t, t.Context(), "GET", url, token, "", &ans); code != http.StatusOK {
			t.Fatalf("%d %s", code, body)
		}
		return ans, time.Since(start)
	}
	var first StateAnswer
	if code, body := ask(t, t.Context(), "GET", srv.URL+"/v1/state", token, "", &first); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if !first.OK || first.Instance == "" || first.Rev == 0 || first.At == "" || first.Build == "" || first.Accruals.RebuiltAt != nil {
		t.Fatalf("answer %+v", first)
	}
	if f, ok := first.Feeds[FeedSaleHomes]; !ok || f.State != "new" || f.ImportedHub != nil || f.AppliedHub != nil || f.Problem == nil {
		t.Fatalf("a feed never read: %+v", first.Feeds)
	}
	// Another instance or rev: at once.
	if ans, d := state("another", first.Rev, 20); d > 5*time.Second || ans.Rev != first.Rev {
		t.Fatalf("another instance: %+v in %s", ans, d)
	}
	if ans, d := state(first.Instance, first.Rev-1, 20); d > 5*time.Second || ans.Rev != first.Rev {
		t.Fatalf("another rev: %+v in %s", ans, d)
	}
	// Nothing changes, the calls themselves included: the whole wait, then the same rev.
	if ans, d := state(first.Instance, first.Rev, 1); d < time.Second || ans.Rev != first.Rev || ans.Instance != first.Instance {
		t.Fatalf("an idle wait: %+v in %s", ans, d)
	}
	// A commit of another process ends the wait.
	other, err := db.Open(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	go func() {
		time.Sleep(400 * time.Millisecond)
		other.RW.Exec(`INSERT INTO cursors(name, value, updated_at) VALUES ('news', 'x', 'now')`)
	}()
	if ans, d := state(first.Instance, first.Rev, 20); d > 10*time.Second || ans.Rev <= first.Rev {
		t.Fatalf("a wait with a commit: %+v in %s", ans, d)
	}
	for _, bad := range []string{"wait=26", "wait=-1", "wait=x", "rev=x"} {
		if code, _ := ask(t, t.Context(), "GET", srv.URL+"/v1/state?"+bad, token, "", nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}
	for _, scope := range []string{auth.ScopeRead, auth.ScopeDecide} {
		if code, _ := ask(t, t.Context(), "GET", srv.URL+"/v1/state", issueKey(t, s, scope, scope), "", nil); code != http.StatusForbidden {
			t.Errorf("a key with %s: %d", scope, code)
		}
	}
	// A restart is another instance over the same file.
	again := httptest.NewServer(server.New(s, quiet, "test").Mux)
	defer again.Close()
	var second StateAnswer
	ask(t, t.Context(), "GET", again.URL+"/v1/state", token, "", &second)
	if second.Instance == "" || second.Instance == first.Instance {
		t.Fatalf("instance after a restart: %q, before %q", second.Instance, first.Instance)
	}
}

func TestTheEndOfTheCallOrOfTheServerEndsTheWait(t *testing.T) {
	s := openTestStore(t)
	w := newRevWatch(s)
	seen, err := w.now()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	w.wait(ctx, nil, seen, 20*time.Second)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("a call that ended was held %s", d)
	}

	token := issueKey(t, s, "hub-server", auth.ScopePayouts)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	run, stop := context.WithCancel(t.Context())
	defer stop()
	stopped := make(chan error, 1)
	go func() { stopped <- server.New(s, quiet, "test").Run(run, addr, false) }()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if resp, err := http.Get("http://" + addr + "/health"); err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(end) {
			t.Fatal("the server did not start")
		}
	}
	var ans StateAnswer
	ask(t, t.Context(), "GET", "http://"+addr+"/v1/state", token, "", &ans)
	time.AfterFunc(300*time.Millisecond, stop)
	start = time.Now()
	code, body := ask(t, t.Context(), "GET", "http://"+addr+"/v1/state?instance="+ans.Instance+"&rev="+strconv.FormatInt(ans.Rev, 10)+"&wait=25", token, "", nil)
	if d := time.Since(start); code != http.StatusOK || d > 5*time.Second {
		t.Fatalf("the wait at a shutdown: %d %s in %s", code, body, d)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	// A connection opened and never used is given its five seconds by net/http itself. A call that held the server would
	// end the shutdown at its fifteenth second, with an error.
	case <-time.After(20 * time.Second):
		t.Fatal("the server waited for the call")
	}
}
