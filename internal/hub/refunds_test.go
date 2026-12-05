package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/ts"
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

// ---- hub_refunds_from: refunds dated before the cutoff are history ----

const refundsCutoff = "2026-11-01T00:00:00+03:00" // MSK midnight, 2026-10-31T21:00:00Z

func setRefundsFrom(t *testing.T, b *bench, v string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"source": "test", "settings": map[string]string{SettingRefundsFrom: v}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ImportBusiness(b.ctx, b.store.RW, raw, b.clock.Now()); err != nil {
		t.Fatal(err)
	}
}

// pageLinks is linkedRefunds of a page as RowsAsOf calls it.
func pageLinks(t *testing.T, b *bench, page string) links {
	t.Helper()
	set, err := LoadSettings(b.ctx, b.store.RO)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := set.Days("hold_days")
	if err != nil {
		t.Fatal(err)
	}
	holdTypes, err := set.Set("hold_types")
	if err != nil {
		t.Fatal(err)
	}
	from, err := set.OptionalTime(SettingRefundsFrom)
	if err != nil {
		t.Fatal(err)
	}
	ex, err := LoadExceptions(b.ctx, b.store.RO)
	if err != nil {
		t.Fatal(err)
	}
	lk, err := linkedRefunds(b.ctx, b.store.RO, page, ex, holdTypes, hold, from)
	if err != nil {
		t.Fatal(err)
	}
	return lk
}

// syncAt moves the clock to at, syncs and syncs again an hour later: the refunds added before it are learned at at.
// It returns that later moment, up to which the mirror is proven.
func syncAt(b *bench, at string) time.Time {
	b.t.Helper()
	b.clock.now = mustTime(at)
	b.sync()
	b.clock.advance(time.Hour)
	b.sync()
	return b.clock.Now().Truncate(time.Second)
}

// rowsOf is RowsAsOf of alfa-1 as ledger knows it after the last sync.
func rowsOf(t *testing.T, b *bench, from, to time.Time) Checked {
	t.Helper()
	cut := b.clock.Now().Truncate(time.Second)
	if cut.Before(to) {
		cut = to
	}
	c, err := RowsAsOf(b.ctx, b.store.RO, "alfa-1", from, to, cut)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func monthNetOf(t *testing.T, b *bench, month string, asOf time.Time) string {
	t.Helper()
	rep, err := MonthNet(b.ctx, b.store.RO, month, asOf)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rep.Pages {
		if p.Page == "alfa-1" {
			if p.Status != "ok" {
				t.Fatalf("%s: %+v", month, p)
			}
			return p.Net
		}
	}
	t.Fatalf("%s: no alfa-1 in %+v", month, rep.Pages)
	return ""
}

func notes(c Checked) string { return strings.Join(c.Notes, "\n") }

// A refund of a month that was never closed, learned long after the cutoff: history at its own date. The payment
// stands, nothing moves to the month ledger learned it in, and only the refund's own month notes it.
func TestHistoricalRefundOfAMonthNeverClosed(t *testing.T) {
	b := newBench(t)
	setRefundsFrom(t, b, refundsCutoff)
	b.hub.tx("alfa-1", "1", "2026-05-12T10:00:00Z", "tip", 6_000, "USD", "h1")
	b.sync()
	b.hub.tx("alfa-1", "2", "2026-05-14T10:00:00Z", "chargeback", -6_000, "USD", "h1:chargeback")
	now := syncAt(b, "2026-12-08T09:00:00+03:00")

	lk := pageLinks(t, b, "alfa-1")
	r := lk.byRefund["2"]
	if r == nil || !r.Historical || r.Cancel || !r.At.Equal(mustTime("2026-05-14T10:00:00Z")) || lk.byPayment["1"] != nil {
		t.Fatalf("link %+v, by payment %+v", r, lk.byPayment)
	}
	may := rowsOf(t, b, mustTime("2026-05-01"), mustTime("2026-06-01"))
	if keys(may) != "1" || len(may.Refunds) != 0 ||
		notes(may) != "alfa-1: исторический возврат $6.00 от 14.05.2026 (до отсечки), не вычитается" {
		t.Fatalf("May: %s %q %+v", keys(may), may.Notes, may.Refunds)
	}
	dec := rowsOf(t, b, mustTime("2026-12-01"), now)
	if len(dec.Rows) != 0 || len(dec.Notes) != 0 || len(dec.Refunds) != 0 {
		t.Fatalf("December: %+v", dec)
	}
	if got := monthNetOf(t, b, "2026-05", now); got != "6.00" {
		t.Fatalf("May net %s", got)
	}
	if got := monthNetOf(t, b, "2026-12", now); got != "0.00" {
		t.Fatalf("December net %s", got)
	}
}

// A refund of a closed month learned after the cutoff: the old rule moved it to the moment ledger learned it, the
// cutoff keeps it history. The closed month does not drift and the month it was learned in is not charged.
func TestHistoricalRefundOfAClosedMonth(t *testing.T) {
	b := newBench(t)
	setRefundsFrom(t, b, refundsCutoff)
	b.hub.tx("alfa-1", "1", "2026-08-10T10:00:00Z", "tip", 5_000, "USD", "c1")
	b.hub.tx("alfa-1", "2", "2026-08-12T10:00:00Z", "subscription", 2_000, "USD", "c2")
	b.sync()
	lockMonth(t, b, "2026-08", "2026-09-10T12:00:00+03:00")
	closed := monthNetOf(t, b, "2026-08", b.clock.Now().Truncate(time.Second))
	b.hub.tx("alfa-1", "3", "2026-08-25T10:00:00Z", "refund", -5_000, "USD", "c1:reversal")
	now := syncAt(b, "2026-12-08T09:00:00+03:00")

	if r := pageLinks(t, b, "alfa-1").byRefund["3"]; r == nil || !r.Historical {
		t.Fatalf("link %+v", r)
	}
	if got := monthNetOf(t, b, "2026-08", now); closed != "7.00" || got != closed {
		t.Fatalf("August drifted: %s, closed with %s", got, closed)
	}
	aug := rowsOf(t, b, mustTime("2026-08-01"), mustTime("2026-09-01"))
	if keys(aug) != "1,2" || notes(aug) != "alfa-1: исторический возврат $5.00 от 25.08.2026 (до отсечки), не вычитается" {
		t.Fatalf("August: %s %q", keys(aug), aug.Notes)
	}
	if got := monthNetOf(t, b, "2026-12", now); got != "0.00" {
		t.Fatalf("December net %s", got)
	}
}

// A refund dated after the cutoff in a month still open: deducted at its own date as before.
func TestRefundAfterTheCutoffInAnOpenMonth(t *testing.T) {
	b := newBench(t)
	setRefundsFrom(t, b, refundsCutoff)
	b.hub.tx("alfa-1", "1", "2026-11-02T10:00:00Z", "tip", 4_000, "USD", "n1")
	b.sync()
	b.hub.tx("alfa-1", "2", "2026-11-20T10:00:00Z", "chargeback", -4_000, "USD", "n1:reversal")
	now := syncAt(b, "2026-12-08T09:00:00+03:00")

	nov := rowsOf(t, b, mustTime("2026-11-01"), mustTime("2026-12-01"))
	if keys(nov) != "1,2" || len(nov.Refunds) != 1 || nov.Refunds[0].Historical || !nov.Rows[1].Refund ||
		!nov.Rows[1].At.Equal(mustTime("2026-11-20T10:00:00Z")) ||
		notes(nov) != "alfa-1: возврат $4.00 за платёж от 02.11, вычтен 20.11" {
		t.Fatalf("November: %s %q %+v", keys(nov), nov.Notes, nov.Refunds)
	}
	if got := monthNetOf(t, b, "2026-11", now); got != "0.00" {
		t.Fatalf("November net %s", got)
	}
}

// A live refund dated after the cutoff of a payment made before it, in a closed month: deducted when it happened.
func TestLiveRefundOfAPaymentBeforeTheCutoff(t *testing.T) {
	b := newBench(t)
	setRefundsFrom(t, b, refundsCutoff)
	b.hub.tx("alfa-1", "1", "2026-10-20T10:00:00Z", "tip", 10_000, "USD", "o1")
	b.sync()
	lockMonth(t, b, "2026-10", "2026-11-12T12:00:00+03:00")
	b.hub.tx("alfa-1", "2", "2026-12-10T10:00:00Z", "chargeback", -10_000, "USD", "o1:chargeback")
	now := syncAt(b, "2026-12-12T09:00:00+03:00")

	dec := rowsOf(t, b, mustTime("2026-12-01"), now)
	if keys(dec) != "2" || !dec.Rows[0].Refund || dec.Rows[0].NetMills != -10_000 ||
		!dec.Rows[0].At.Equal(mustTime("2026-12-10T10:00:00Z")) || len(dec.Refunds) != 1 || dec.Refunds[0].Historical {
		t.Fatalf("December: %s %+v", keys(dec), dec)
	}
	if got := monthNetOf(t, b, "2026-10", now); got != "10.00" {
		t.Fatalf("October net %s", got)
	}
	if got := monthNetOf(t, b, "2026-12", now); got != "-10.00" {
		t.Fatalf("December net %s", got)
	}
}

// A source that dates the refund like its payment: a payment before the cutoff, the refund learned after it. Its
// date says nothing, so it is not swallowed as history: it is deducted when ledger learned it.
func TestRefundDatedLikeItsPaymentLearnedAfterTheCutoff(t *testing.T) {
	b := newBench(t)
	setRefundsFrom(t, b, refundsCutoff)
	b.hub.tx("alfa-1", "1", "2026-10-20T10:00:00Z", "tip", 10_000, "USD", "l1")
	b.sync()
	lockMonth(t, b, "2026-10", "2026-11-12T12:00:00+03:00")
	b.hub.tx("alfa-1", "2", "2026-10-20T10:00:00Z", "chargeback", -10_000, "USD", "l1:reversal")
	learned := mustTime("2026-12-12T09:00:00+03:00")
	now := syncAt(b, "2026-12-12T09:00:00+03:00")

	if r := pageLinks(t, b, "alfa-1").byRefund["2"]; r == nil || r.Historical || r.Cancel || !r.At.Equal(learned) {
		t.Fatalf("link %+v", r)
	}
	dec := rowsOf(t, b, mustTime("2026-12-01"), now)
	if keys(dec) != "2" || !dec.Rows[0].Refund || !dec.Rows[0].At.Equal(learned) {
		t.Fatalf("December: %s %+v", keys(dec), dec.Rows)
	}
	oct := rowsOf(t, b, mustTime("2026-10-01"), mustTime("2026-11-01"))
	if keys(oct) != "1" || len(oct.Notes) != 0 {
		t.Fatalf("October: %s %q", keys(oct), oct.Notes)
	}
}

// A refund-shaped minus before the cutoff whose payment ledger never mirrored (before the hub's window): a note,
// not a refusal of the page.
func TestUnlinkedMinusBeforeTheCutoff(t *testing.T) {
	b := newBench(t)
	setRefundsFrom(t, b, refundsCutoff)
	b.hub.tx("alfa-1", "1", "2026-04-20T10:00:00Z", "tip", 3_000, "USD", "u1") // before hub_window_start
	b.hub.tx("alfa-1", "3", "2026-06-05T10:00:00Z", "tip", 1_000, "USD", "u3")
	b.sync()
	b.hub.tx("alfa-1", "2", "2026-06-03T10:00:00Z", "chargeback", -3_000, "USD", "u1:chargeback")
	now := syncAt(b, "2026-12-08T09:00:00+03:00")

	if lk := pageLinks(t, b, "alfa-1"); len(lk.sorted) != 0 {
		t.Fatalf("no payment, no link: %+v", lk.sorted)
	}
	jun := rowsOf(t, b, mustTime("2026-06-01"), mustTime("2026-07-01"))
	if keys(jun) != "3" || len(jun.Refunds) != 0 ||
		notes(jun) != "alfa-1: исторический возврат $3.00 от 03.06.2026 (до отсечки), не вычитается" {
		t.Fatalf("June: %s %q", keys(jun), jun.Notes)
	}
	if got := monthNetOf(t, b, "2026-06", now); got != "1.00" {
		t.Fatalf("June net %s", got)
	}
}

// A live minus after the cutoff whose payment is older than the hub's window or the page's start: ledger does not
// deduct a sale it never counted by itself. The page refuses until the owner decides the row in hub-exceptions.
func TestUnlinkedMinusAfterTheCutoffNeedsADecision(t *testing.T) {
	decision := "| Страница | transactionRef | Дата UTC | Net | Решение | Основание |\n|---|---|---|---|---|---|\n" +
		"| alfa-1 | 7001:chargeback | 2026-12-05 10:00:00 | -3.00 | возврат | синтетика |\n"
	start := "| Страница | Начало UTC | Основание |\n|---|---|---|\n| alfa-1 | 2026-06-01 00:00:00 | синтетика |\n"
	for _, tc := range []struct{ name, paid, start string }{
		{"before the hub window", "2026-04-20T10:00:00Z", ""},
		{"before the page start", "2026-05-20T10:00:00Z", start},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBench(t)
			setRefundsFrom(t, b, refundsCutoff)
			if tc.start != "" {
				importExceptions(t, b, "x", tc.start)
			}
			b.hub.tx("alfa-1", "1", tc.paid, "tip", 3_000, "USD", "7001")
			b.sync()
			b.hub.tx("alfa-1", "2", "2026-12-05T10:00:00Z", "chargeback", -3_000, "USD", "7001:chargeback")
			now := syncAt(b, "2026-12-08T09:00:00+03:00")

			if _, err := Rows(b.ctx, b.store.RO, "alfa-1", mustTime("2026-12-01"), now); !IsRefusal(err) ||
				!strings.Contains(err.Error(), "(ref 7001:chargeback) — холд или решение не известны") {
				t.Fatalf("a live minus without its payment: %v", err)
			}
			importExceptions(t, b, "x", tc.start+"\n"+decision)
			dec := rowsOf(t, b, mustTime("2026-12-01"), now)
			if keys(dec) != "2" || dec.Rows[0].Decision != "возврат" || dec.Rows[0].NetMills != -3_000 {
				t.Fatalf("decided: %s %+v", keys(dec), dec.Rows)
			}
		})
	}
}

// The cutoff is MSK midnight: a refund a second before it is history, one at it is live.
func TestRefundsCutoffAtMSKMidnight(t *testing.T) {
	b := newBench(t)
	setRefundsFrom(t, b, refundsCutoff)
	b.hub.tx("alfa-1", "1", "2026-10-25T10:00:00Z", "tip", 2_000, "USD", "b1")
	b.hub.tx("alfa-1", "3", "2026-10-26T10:00:00Z", "tip", 3_000, "USD", "b3")
	b.sync()
	b.hub.tx("alfa-1", "2", "2026-10-31T20:59:59Z", "refund", -2_000, "USD", "b1:reversal")
	b.hub.tx("alfa-1", "4", "2026-10-31T21:00:00Z", "refund", -3_000, "USD", "b3:reversal")
	syncAt(b, "2026-12-08T09:00:00+03:00")

	lk := pageLinks(t, b, "alfa-1")
	if r := lk.byRefund["2"]; r == nil || !r.Historical {
		t.Fatalf("a second before: %+v", r)
	}
	if r := lk.byRefund["4"]; r == nil || r.Historical || !r.At.Equal(mustTime(refundsCutoff)) {
		t.Fatalf("at the cutoff: %+v", r)
	}
	oct := rowsOf(t, b, mustTime("2026-10-01"), mustTime("2026-11-01"))
	if keys(oct) != "1,3" || notes(oct) != "alfa-1: исторический возврат $2.00 от 31.10.2026 (до отсечки), не вычитается" {
		t.Fatalf("October: %s %q", keys(oct), oct.Notes)
	}
	nov := rowsOf(t, b, mustTime("2026-11-01"), mustTime("2026-12-01"))
	if keys(nov) != "4" || !nov.Rows[0].Refund || nov.Rows[0].NetMills != -3_000 ||
		notes(nov) != "alfa-1: возврат $3.00 за платёж от 26.10, вычтен 01.11" {
		t.Fatalf("November: %s %q", keys(nov), nov.Notes)
	}
}

// No cutoff, or a blank one: the old rule exactly, and no error for the missing setting.
func TestNoRefundsCutoffIsTheOldRule(t *testing.T) {
	results := map[string]string{}
	for _, tc := range []struct{ name, value string }{{"unset", ""}, {"blank", " "}, {"set", refundsCutoff}} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBench(t)
			switch tc.name {
			case "blank":
				b.exec(`INSERT INTO settings(key, value, note, updated_at) VALUES (?, ?, 'test', ?)`, SettingRefundsFrom,
					tc.value, ts.Format(b.clock.Now()))
			case "set":
				setRefundsFrom(t, b, tc.value)
			}
			b.hub.tx("alfa-1", "1", "2026-09-05T10:00:00Z", "tip", 2_000, "USD", "t1")
			b.hub.tx("alfa-1", "3", "2026-04-20T10:00:00Z", "tip", 1_000, "USD", "t3") // before hub_window_start
			b.sync()
			b.hub.tx("alfa-1", "2", "2026-09-20T10:00:00Z", "chargeback", -2_000, "USD", "t1:reversal")
			b.hub.tx("alfa-1", "4", "2026-07-10T10:00:00Z", "chargeback", -1_000, "USD", "t3:reversal")
			now := syncAt(b, "2026-12-08T09:00:00+03:00")

			sep := rowsOf(t, b, mustTime("2026-09-01"), now)
			raw, err := json.Marshal(sep)
			if err != nil {
				t.Fatal(err)
			}
			results[tc.name] = string(raw)
			_, jul := Rows(b.ctx, b.store.RO, "alfa-1", mustTime("2026-07-01"), mustTime("2026-08-01"))
			if tc.name == "set" {
				if keys(sep) != "1" || len(sep.Refunds) != 0 || jul != nil {
					t.Fatalf("with the cutoff: %s %+v, July %v", keys(sep), sep.Refunds, jul)
				}
				return
			}
			if keys(sep) != "1,2" || len(sep.Refunds) != 1 || sep.Refunds[0].Historical ||
				!sep.Rows[1].At.Equal(mustTime("2026-09-20T10:00:00Z")) {
				t.Fatalf("the old rule: %s %+v", keys(sep), sep.Refunds)
			}
			if !IsRefusal(jul) {
				t.Fatalf("an unlinked minus refuses without the cutoff: %v", jul)
			}
		})
	}
	if results["unset"] != results["blank"] {
		t.Fatalf("blank is not unset:\n%s\n%s", results["unset"], results["blank"])
	}
	b := newBench(t)
	raw := []byte(`{"source": "test", "settings": {"hub_refunds_from": "first of November"}}`)
	if _, err := ImportBusiness(b.ctx, b.store.RW, raw, b.clock.Now()); err == nil ||
		!strings.Contains(err.Error(), "hub_refunds_from") {
		t.Fatalf("a bad cutoff imported: %v", err)
	}
}
