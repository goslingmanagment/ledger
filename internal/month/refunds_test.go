package month

import (
	"math"
	"sort"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/hub"
)

// A request pays back the refunds available before it first, then covers payments for its amount plus them.
func TestFifoCoversRefundsFirst(t *testing.T) {
	d := func(day int) time.Time { return time.Date(2026, 10, day, 12, 0, 0, 0, time.UTC) }
	a := &Payment{Key: "a", T: d(1), Net: 100, Avail: d(1)}
	r := &Payment{Key: "r", T: d(2), Net: -20, Avail: d(2)} // a late refund: available at once
	b := &Payment{Key: "b", T: d(3), Net: 50, Avail: d(3)}
	r2 := &Payment{Key: "r2", T: d(6), Net: -5, Avail: d(6)}
	c := &Payment{Key: "c", T: d(5), Net: 30, Avail: d(7)}
	q1 := &Request{Key: "q1", T: d(4), Amount: 120}
	q2 := &Request{Key: "q2", T: d(8), Amount: 35}
	fifo([]*Payment{a, r, b, r2, c}, []*Request{q1, q2}, nil)
	covered := func(p *Payment) map[*Request]float64 {
		out := map[*Request]float64{}
		for _, part := range p.Parts {
			out[part.Req] += part.Amt
		}
		return out
	}
	for _, x := range []struct {
		p    *Payment
		want map[*Request]float64
	}{
		{a, map[*Request]float64{q1: 100}},
		{r, map[*Request]float64{q1: -20}},
		{b, map[*Request]float64{q1: 40, q2: 10}},
		{r2, map[*Request]float64{q2: -5}},
		{c, map[*Request]float64{q2: 30}},
	} {
		got := covered(x.p)
		if len(got) != len(x.want) {
			t.Errorf("%s: %v, want %v", x.p.Key, got, x.want)
		}
		for q, v := range x.want {
			if math.Abs(got[q]-v) > 1e-9 {
				t.Errorf("%s by %s: %v, want %v", x.p.Key, q.Key, got[q], v)
			}
		}
	}
	if q1.Avail != 130 || q1.Excess != 0 || q2.Avail != 35 || q2.Excess != 0 {
		t.Fatalf("q1 %v/%v q2 %v/%v", q1.Avail, q1.Excess, q2.Avail, q2.Excess)
	}
}

// withRows adds hub rows to the golden source.
type withRows struct {
	fakeSource
	extra map[string][]hub.Row
}

func (f withRows) Rows(page string, from, to time.Time) (hub.Checked, error) {
	ck, err := f.fakeSource.Rows(page, from, to)
	if err != nil {
		return ck, err
	}
	for _, r := range f.extra[page] {
		if !r.At.Before(from) && r.At.Before(to) {
			ck.Rows = append(ck.Rows, r)
		}
	}
	sort.SliceStable(ck.Rows, func(i, j int) bool {
		if !ck.Rows[i].At.Equal(ck.Rows[j].At) {
			return ck.Rows[i].At.Before(ck.Rows[j].At)
		}
		return ck.Rows[i].Key < ck.Rows[j].Key
	})
	return ck, nil
}

func minus(key, at string, mills int64) hub.Row {
	t := parseT(at)
	return hub.Row{Page: "alfa-1", Key: key, At: t, NetMills: mills, Type: "chargeback", Avail: t, Refund: true}
}

func findPayment(cv *Cover, page, key string) *Payment {
	for _, p := range cv.Rows[page] {
		if p.Key == key {
			return p
		}
	}
	return nil
}

func findRequest(cv *Cover, page, at string) *Request {
	for _, q := range cv.Reqs {
		if q.Page == page && q.T.Equal(parseT(at)) {
			return q
		}
	}
	return nil
}

// A late refund is a negative payment shared like any other: on the page it lowers what was earned by
// refund × rate × share. The next request pays it back first, the estimate of what it carries stays its amount
// (k unchanged), and nothing stays on the page because of it, even while the refunded payment is still in its hold.
func TestRefundsInTheCard(t *testing.T) {
	g, rows := loadGolden(t)
	cfg := goldenConfig(g)
	base, err := BuildCover(cfg, fakeSource{g}, rows, parseT(g.AsOf))
	if err != nil {
		t.Fatal(err)
	}
	baseCard, err := BuildCard(base, "2026-10", g.Tabs)
	if err != nil {
		t.Fatal(err)
	}
	const partial = "2026-09-21T16:38:24+03:00" // an alfa-1 request that left about $299 on the page

	t.Run("on the page", func(t *testing.T) {
		cv, err := BuildCover(cfg, withRows{fakeSource{g}, map[string][]hub.Row{"alfa-1": {
			minus("zz-r", "2026-10-28T12:00:00+03:00", -20_000)}}}, rows, parseT(g.AsOf)) // after the page's last request
		if err != nil {
			t.Fatal(err)
		}
		card, err := BuildCard(cv, "2026-10", g.Tabs)
		if err != nil {
			t.Fatal(err)
		}
		want := -20 * 0.95 * cfg.Share
		was, now := baseCard.Totals(), card.Totals()
		if math.Abs(now.Net-was.Net+20) > 1e-6 || math.Abs(now.Earned-was.Earned-want) > 1e-6 ||
			math.Abs(now.Page-was.Page-want) > 1e-6 || math.Abs(*now.Decision-*was.Decision-want) > 1e-6 ||
			math.Abs(now.Arrived-was.Arrived) > 1e-6 {
			t.Fatalf("was %+v, now %+v, earned should move by %v", was, now, want)
		}
	})

	for _, tc := range []struct {
		name  string
		extra []hub.Row
	}{
		{"an old payment's refund", []hub.Row{minus("zz-r", "2026-09-19T12:00:00+03:00", -20_000)}},
		{"debited in the payment's hold", []hub.Row{ // the request comes between the debit and the end of the hold
			{Page: "alfa-1", Key: "zz-p", At: parseT("2026-09-18T10:00:00+03:00"), NetMills: 20_000, Type: "tip",
				Avail: parseT("2026-09-25T10:00:00+03:00")},
			minus("zz-r", "2026-09-19T12:00:00+03:00", -20_000)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cv, err := BuildCover(cfg, withRows{fakeSource{g}, map[string][]hub.Row{"alfa-1": tc.extra}}, rows, parseT(g.AsOf))
			if err != nil {
				t.Fatal(err)
			}
			q, q0 := findRequest(cv, "alfa-1", partial), findRequest(base, "alfa-1", partial)
			ref := findPayment(cv, "alfa-1", "zz-r")
			if len(ref.Parts) != 1 || ref.Parts[0].Req != q {
				t.Fatalf("the refund is not paid back by the request after it: %+v", ref.Parts)
			}
			var pos float64
			for _, p := range cv.Rows["alfa-1"] {
				for _, part := range p.Parts {
					if part.Req == q && part.Amt > 0 {
						pos += part.Amt
						if p.Key == "zz-p" {
							t.Fatalf("the request covered a payment still in its hold")
						}
					}
				}
			}
			if math.Abs(pos-(q.Amount+20)) > 1e-6 || q.Excess != 0 || math.Abs(q.Avail-(q0.Avail-20)) > 1e-6 {
				t.Fatalf("covered %v of %v, avail %v (was %v), excess %v", pos, q.Amount, q.Avail, q0.Avail, q.Excess)
			}
			if math.Abs(q.Transfer.Est-q0.Transfer.Est) > 1e-6 || math.Abs(q.Transfer.K-q0.Transfer.K) > 1e-9 {
				t.Fatalf("transfer #%d est %v k %v, was %v %v", q.Transfer.N, q.Transfer.Est, q.Transfer.K, q0.Transfer.Est, q0.Transfer.K)
			}
		})
	}
}
