package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// A fan refund or chargeback the platform linked to its payment: the ref of the payment with a suffix and exactly
// the opposite net. ledger deducts it by itself; any other negative row still needs an owner decision.

// refundSuffixes are the ref endings of a minus the platform linked to the payment of the ref before them.
var refundSuffixes = []string{":reversal", ":chargeback"}

// refundTypes are the row types such a minus has.
var refundTypes = map[string]bool{"refund": true, "chargeback": true}

// Refund is a linked fan refund that a result of Rows accounts for.
type Refund struct {
	Page     string    `json:"page"`
	Key      string    `json:"key"`      // the refund's row
	Of       string    `json:"of"`       // the payment's row
	Type     string    `json:"type"`     // the payment's type
	NetMills int64     `json:"netMills"` // negative
	Paid     time.Time `json:"paid"`     // the payment's instant
	Learned  time.Time `json:"learned"`  // the first event of the refund's row
	At       time.Time `json:"at"`       // the accounting instant; for a cancel, the payment's
	Cancel   bool      `json:"cancel"`   // learned before the payment's hold ended: the payment never happened
}

// mirrorTx is a row of hub_transactions with the hub's own instant.
type mirrorTx struct {
	key    string
	at     time.Time
	when   string // occurredAt as the hub wrote it
	net    sql.NullInt64
	cur    sql.NullString
	typ    sql.NullString
	ref    sql.NullString
	event  int64
	fields string
}

// links are the linked refunds of a page, by the refund's and by the payment's row.
type links struct {
	byRefund  map[string]*Refund
	byPayment map[string]*Refund
	sorted    []*Refund
	refRows   map[string]mirrorTx // the refund's row, by key
}

// refundBase is the payment's ref of a linked minus, "" when the ref has no suffix or nothing before it.
func refundBase(ref string) string {
	for _, s := range refundSuffixes {
		if b, ok := strings.CutSuffix(ref, s); ok {
			return b
		}
	}
	return ""
}

func scanMirror(page string, rows *sql.Rows) ([]mirrorTx, error) {
	defer rows.Close()
	var out []mirrorTx
	for rows.Next() {
		var r mirrorTx
		if err := rows.Scan(&r.key, &r.net, &r.cur, &r.typ, &r.ref, &r.event, &r.fields); err != nil {
			return nil, err
		}
		var f struct {
			OccurredAt string `json:"occurredAt"`
		}
		_ = json.Unmarshal([]byte(r.fields), &f)
		t, err := parseHubTime(f.OccurredAt)
		if err != nil {
			return nil, fmt.Errorf("hub_transactions %s/%s: occurredAt %q", page, r.key, f.OccurredAt)
		}
		r.at, r.when = t.UTC(), f.OccurredAt
		out = append(out, r)
	}
	return out, rows.Err()
}

// learnedAt is when ledger first saw the page's mirror row key: its earliest event. The mirror's first_seen_at goes
// with the row when the row leaves the hub's window; events stay.
func learnedAt(ctx context.Context, q ledger.Querier, page, key string) (time.Time, bool, error) {
	prefix := page + "/transactions/" + key
	rows, err := q.QueryContext(ctx, `SELECT received_at FROM events WHERE source = 'hub' AND source_id >= ? AND source_id < ?`,
		prefix+"/", prefix+"0") // '0' follows '/': the range is exactly the ids that start with prefix + "/"
	if err != nil {
		return time.Time{}, false, err
	}
	defer rows.Close()
	var first time.Time
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return time.Time{}, false, err
		}
		t, err := ts.Parse(s)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("events %s: received_at %q", prefix, s)
		}
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	return first, !first.IsZero(), rows.Err()
}

// lockedMonths is when each closed month was closed.
func lockedMonths(ctx context.Context, q ledger.Querier) (map[string]time.Time, error) {
	rows, err := q.QueryContext(ctx, `SELECT month, locked_at FROM periods`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var m, s string
		if err := rows.Scan(&m, &s); err != nil {
			return nil, err
		}
		t, err := ts.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("periods %s: locked_at %q", m, s)
		}
		out[m] = t
	}
	return out, rows.Err()
}

// linkedRefunds finds the page's linked refunds in the whole mirror, whatever their occurredAt. A minus links when
// it has no decision, is USD of type refund or chargeback, its ref is <base>:reversal or <base>:chargeback, it is
// the only minus of that base, and the page has exactly one row with ref <base>: an ordinary counted payment
// (no decision, a hold type, USD, from the page's start) of exactly the opposite net. Anything else is no link and
// stays what it was.
//
// When it was learned (the first event of the refund's row) fixes the rest. Before the payment's hold ended, in a
// month not closed yet, it is a cancel: the payment never happened. Otherwise it is a negative payment at the
// platform's date: the refund's own occurredAt when it differs from the payment's (this hub source copies the
// payment's), else when ledger learned it; a platform date in a month closed before ledger learned it is moved to
// that moment, so a closed month never moves.
func linkedRefunds(ctx context.Context, q ledger.Querier, page string, ex Exceptions, holdTypes map[string]bool,
	hold time.Duration) (links, error) {
	out := links{byRefund: map[string]*Refund{}, byPayment: map[string]*Refund{}, refRows: map[string]mirrorTx{}}
	rows, err := q.QueryContext(ctx, `SELECT key, net_mills, currency, type, ref, event_id, fields FROM hub_transactions
		WHERE page_label = ? AND net_mills < 0 AND (ref GLOB '*:reversal' OR ref GLOB '*:chargeback')`, page)
	if err != nil {
		return out, err
	}
	minus, err := scanMirror(page, rows)
	if err != nil {
		return out, err
	}
	if len(minus) == 0 {
		return out, nil
	}
	perBase := map[string]int{}
	for _, m := range minus {
		perBase[refundBase(m.ref.String)]++
	}
	locked, err := lockedMonths(ctx, q)
	if err != nil {
		return out, err
	}
	closedBy := func(t, at time.Time) bool { // the MSK month of t was closed at or before at
		l, ok := locked[ts.Month(t)]
		return ok && !l.After(at)
	}
	start, hasStart := ex.Starts[page]
	for _, m := range minus {
		base := refundBase(m.ref.String)
		if base == "" || perBase[base] != 1 || !m.cur.Valid || m.cur.String != "USD" || !m.typ.Valid ||
			!refundTypes[m.typ.String] {
			continue
		}
		if _, decided := ex.Rows[RowRef{page, m.ref.String}]; decided {
			continue
		}
		prow, err := q.QueryContext(ctx, `SELECT key, net_mills, currency, type, ref, event_id, fields FROM hub_transactions
			WHERE page_label = ? AND ref = ?`, page, base)
		if err != nil {
			return out, err
		}
		pays, err := scanMirror(page, prow)
		if err != nil {
			return out, err
		}
		if len(pays) != 1 {
			continue
		}
		p := pays[0]
		if _, decided := ex.Rows[RowRef{page, base}]; decided || !p.typ.Valid || !holdTypes[p.typ.String] ||
			!p.cur.Valid || p.cur.String != "USD" || !p.net.Valid || p.net.Int64 != -m.net.Int64 ||
			(hasStart && p.at.Before(start)) {
			continue
		}
		learned, ok, err := learnedAt(ctx, q, page, m.key)
		if err != nil {
			return out, err
		}
		if !ok {
			continue
		}
		r := &Refund{Page: page, Key: m.key, Of: p.key, Type: p.typ.String, NetMills: m.net.Int64, Paid: p.at, Learned: learned}
		if learned.Before(p.at.Add(hold)) && !closedBy(p.at, learned) {
			r.Cancel, r.At = true, p.at
		} else {
			r.At = learned
			if !m.at.Equal(p.at) && !closedBy(m.at, learned) {
				r.At = m.at
			}
		}
		out.byRefund[m.key], out.byPayment[p.key], out.refRows[m.key] = r, r, m
		out.sorted = append(out.sorted, r)
	}
	sort.SliceStable(out.sorted, func(i, j int) bool {
		if !out.sorted[i].At.Equal(out.sorted[j].At) {
			return out.sorted[i].At.Before(out.sorted[j].At)
		}
		return out.sorted[i].Key < out.sorted[j].Key
	})
	return out, nil
}

// cancelNote and refundNote are the card's notes about a linked refund.
func (r *Refund) cancelNote() string {
	return fmt.Sprintf("%s: %s %s $%.2f отменена в холде (узнали %s)", r.Page, r.Type, r.Paid.In(ts.MSK).Format("02.01"),
		float64(-r.NetMills)/1000, r.Learned.In(ts.MSK).Format("02.01"))
}

func (r *Refund) refundNote() string {
	return fmt.Sprintf("%s: возврат $%.2f за %s от %s, вычтен %s", r.Page, float64(-r.NetMills)/1000, r.Type,
		r.Paid.In(ts.MSK).Format("02.01"), r.At.In(ts.MSK).Format("02.01"))
}
