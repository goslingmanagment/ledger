package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/ledger"
)

func lockMonth(t *testing.T, b *bench, month, at string) {
	t.Helper()
	if err := ledger.Lock(b.ctx, b.store.RW, ledger.Period{Month: month, LockedAt: at, AsOf: at, Snapshot: json.RawMessage(`{}`),
		Source: "test"}); err != nil {
		t.Fatal(err)
	}
}

func keys(c Checked) string {
	var ks []string
	for _, r := range c.Rows {
		ks = append(ks, r.Key)
	}
	return strings.Join(ks, ",")
}

// A minus the platform linked to its payment needs no decision: before the payment's hold ended it cancels the
// payment, later it is a negative payment when ledger learned it (this source dates it like the payment).
func TestLinkedRefunds(t *testing.T) {
	b := newBench(t) // hold 5 days
	h := b.hub
	h.tx("alfa-1", "1", "2026-11-01T10:00:00Z", "subscription", 3_990, "USD", "s1")
	h.tx("alfa-1", "2", "2026-11-01T10:00:00Z", "subscription", 3_990, "USD", "s2") // the same fan, the same price
	h.tx("alfa-1", "3", "2026-10-20T10:00:00Z", "tip", 10_000, "USD", "t3")
	h.tx("alfa-1", "6", "2026-08-10T10:00:00Z", "tip", 5_000, "USD", "t6")
	h.tx("alfa-1", "7", "2026-08-10T10:00:00Z", "chargeback", -5_000, "USD", "t6:reversal")
	h.tx("alfa-1", "8", "2026-08-11T10:00:00Z", "refund", -5_000, "USD", "t6:chargeback") // a second minus to t6
	h.tx("alfa-1", "9", "2026-09-05T10:00:00Z", "tip", 2_000, "USD", "t9")
	h.tx("alfa-1", "11", "2026-10-02T10:00:00Z", "tip", 1_000, "USD", "t11")
	b.sync()
	lockMonth(t, b, "2026-09", "2026-10-10T12:00:00+03:00")
	b.clock.advance(24 * time.Hour) // 2026-11-05 06:00 MSK: the hold of s1 ends 06.11 13:00 MSK
	h.tx("alfa-1", "4", "2026-11-01T10:00:00Z", "chargeback", -3_990, "USD", "s1:reversal")
	h.tx("alfa-1", "5", "2026-10-20T10:00:00Z", "refund", -10_000, "USD", "t3:chargeback")
	h.tx("alfa-1", "10", "2026-09-20T10:00:00Z", "chargeback", -2_000, "USD", "t9:reversal")  // its own date, in a closed month
	h.tx("alfa-1", "12", "2026-10-15T10:00:00Z", "chargeback", -1_000, "USD", "t11:reversal") // its own date, an open month
	// A run stamps its events with the moment it starts and proves the window up to it.
	learned := b.clock.Now().Truncate(time.Second)
	b.sync()
	b.clock.advance(time.Hour)
	now := b.clock.Now().Truncate(time.Second)
	b.sync()

	c, err := Rows(b.ctx, b.store.RO, "alfa-1", mustTime("2026-09-01"), now)
	if err != nil {
		t.Fatal(err)
	}
	if got := keys(c); got != "9,11,12,3,2,10,5" {
		t.Fatalf("rows %s", got)
	}
	byKey := map[string]Row{}
	var sum int64
	for _, r := range c.Rows {
		byKey[r.Key] = r
		sum += r.NetMills
	}
	if sum != 2_000+1_000+10_000+3_990-1_000-2_000-10_000 {
		t.Fatalf("net %d", sum)
	}
	for k, at := range map[string]time.Time{"5": learned, "10": learned, "12": mustTime("2026-10-15T10:00:00Z")} {
		r := byKey[k]
		if !r.Refund || !r.At.Equal(at) || !r.Avail.Equal(at) || r.Decision != "" {
			t.Errorf("refund %s: %+v, want at %v", k, r, at)
		}
	}
	if r := byKey["2"]; r.Refund || !r.Avail.Equal(r.At.Add(5*24*time.Hour)) {
		t.Errorf("the twin is an ordinary payment: %+v", r)
	}
	wantNotes := []string{
		"alfa-1: платёж 01.11 $3.99 отменён в холде (узнали 05.11)",
		"alfa-1: возврат $1.00 за платёж от 02.10, вычтен 15.10",
		"alfa-1: возврат $2.00 за платёж от 05.09, вычтен 05.11",
		"alfa-1: возврат $10.00 за платёж от 20.10, вычтен 05.11",
	}
	if strings.Join(c.Notes, "\n") != strings.Join(wantNotes, "\n") {
		t.Fatalf("notes %q", c.Notes)
	}
	cancels := 0
	for _, r := range c.Refunds {
		if !r.Learned.Equal(learned) {
			t.Errorf("learned %+v", r)
		}
		if r.Cancel {
			cancels++
			if r.Key != "4" || r.Of != "1" {
				t.Errorf("cancel %+v", r)
			}
		}
	}
	if len(c.Refunds) != 4 || cancels != 1 {
		t.Fatalf("refunds %+v", c.Refunds)
	}

	// As ledger knew it when the refunds came: the payment of s1 stands, in its hold, and no minus is there yet.
	c, err = Rows(b.ctx, b.store.RO, "alfa-1", mustTime("2026-09-01"), learned)
	if err != nil {
		t.Fatal(err)
	}
	if got := keys(c); got != "9,11,3,1,2" || len(c.Notes) != 0 || len(c.Refunds) != 0 {
		t.Fatalf("before learned: %s %q %+v", got, c.Notes, c.Refunds)
	}
	if r := c.Rows[3]; !r.Avail.After(learned) {
		t.Fatalf("s1 should be in its hold: %+v", r)
	}
	// A window that ends before the refund's instant but a cut after it: the cancel is known, the refund is later.
	c, err = RowsAsOf(b.ctx, b.store.RO, "alfa-1", mustTime("2026-10-16"), mustTime("2026-11-02"), now)
	if err != nil || keys(c) != "3,2" || len(c.Notes) != 1 {
		t.Fatalf("cut after the window: %s %q %v", keys(c), c.Notes, err)
	}

	nov, err := MonthNet(b.ctx, b.store.RO, "2026-11", now)
	if err != nil {
		t.Fatal(err)
	}
	if p := nov.Pages[0]; p.Page != "alfa-1" || p.Net != "-8.01" || p.Rows != 3 {
		t.Fatalf("November: %+v", p)
	}
	if early, _ := MonthNet(b.ctx, b.store.RO, "2026-11", learned); early.Pages[0].Net != "7.98" {
		t.Fatalf("November before learned: %+v", early.Pages[0])
	}
	if v, err := NetExcluded(b.ctx, b.store.RO, "alfa-1", mustTime("2026-11-01"), now); err != nil || v != -8.01 {
		t.Fatalf("plan line net %v %v", v, err)
	}

	// Two minuses to one payment: no link, a refusal in their window and none outside it.
	if _, err := Rows(b.ctx, b.store.RO, "alfa-1", mustTime("2026-08-01"), mustTime("2026-09-01")); !IsRefusal(err) ||
		!strings.Contains(err.Error(), "(ref t6:reversal) — холд или решение не известны") {
		t.Fatalf("a second minus: %v", err)
	}
}

// The month of the payment closed before ledger learned of the cancel: it never moves, the minus comes at learned.
// Closed after that: the close already saw the cancel, and it stays one.
func TestLinkedCancelAndTheClose(t *testing.T) {
	for _, tc := range []struct {
		name, locked string
		cancel       bool
	}{
		{"open", "", true},
		{"closed after learned", "2026-11-04T09:00:00+03:00", true},
		{"closed before learned", "2026-11-03T12:00:00+03:00", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBench(t)
			b.clock.now = mustTime("2026-11-03T06:00:00+03:00")
			b.hub.tx("alfa-1", "1", "2026-10-30T10:00:00Z", "subscription", 4_990, "USD", "a1") // hold ends 04.11 13:00 MSK
			b.hub.tx("alfa-1", "2", "2026-10-31T10:00:00Z", "tip", 2_000, "USD", "a2")
			b.sync()
			b.clock.advance(24 * time.Hour)
			b.hub.tx("alfa-1", "3", "2026-10-30T10:00:00Z", "chargeback", -4_990, "USD", "a1:reversal")
			learned := b.clock.Now().Truncate(time.Second)
			b.sync()
			if tc.locked != "" {
				lockMonth(t, b, "2026-10", tc.locked)
			}
			b.clock.advance(6 * time.Hour)
			now := b.clock.Now().Truncate(time.Second)
			b.sync()
			c, err := Rows(b.ctx, b.store.RO, "alfa-1", mustTime("2026-10-01"), now)
			if err != nil {
				t.Fatal(err)
			}
			want := "2"
			if !tc.cancel {
				want = "1,2,3"
			}
			if keys(c) != want || len(c.Refunds) != 1 || c.Refunds[0].Cancel != tc.cancel {
				t.Fatalf("%s %+v", keys(c), c.Refunds)
			}
			if !tc.cancel && (!c.Rows[2].At.Equal(learned) || c.Rows[2].NetMills != -4_990) {
				t.Fatalf("the minus: %+v", c.Rows[2])
			}
			oct, err := MonthNet(b.ctx, b.store.RO, "2026-10", now)
			if err != nil {
				t.Fatal(err)
			}
			if want := map[bool]string{true: "2.00", false: "6.99"}[tc.cancel]; oct.Pages[0].Net != want {
				t.Fatalf("October %+v, want %s", oct.Pages[0], want)
			}
		})
	}
}
