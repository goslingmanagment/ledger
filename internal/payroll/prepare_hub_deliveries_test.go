package payroll

import (
	"strings"
	"testing"

	"github.com/goslingmanagment/ledger/internal/db"
)

// All names, IDs, pages, and amounts below are synthetic.

// deliveryAt is when the payouts below are prepared: today is 20.11, after alfa's unpaid period (18.11 only), so a day
// between the period's end and today tells periodTo from the scoped window that runs through today.
const deliveryAt = "2026-11-20T10:00:00+03:00"

// deliveryLine is one counted line of sale 9500 in a current Hub report of its own shift.
type deliveryLine struct {
	person string
	shift  int64
	date   string
	amount string
}

// deliveryCase is sale 9500 on the Hub-basis day 18.11 and Hub's active decision #95 about it.
type deliveryCase struct {
	kind     string // owner when empty
	shares   string // alfa 100% when empty
	netMills int64  // 100_000 when 0
	applied  string // applied_deliveries; "" — none
	pending  string // pending_deliveries; "" — NULL, as an older Hub leaves it
	appealed string // appealed_persons; "" — none
	lines    []deliveryLine
	alfaPaid bool // alfa is paid in full first: nothing to pay, no period
}

func (c deliveryCase) put(t *testing.T) *db.Store {
	t.Helper()
	s, ctx := setupTwoPeopleTabs(t)
	if c.alfaPaid {
		importJournal(t, s, ctx, "2026-11-19T11:00:00+03:00", payout(1, "2026-11-19", "Альфа", "Alpha", "25.00", "выплата"))
		rebuild(t, s, ctx, "2026-11-19T12:00:00+03:00")
	}
	kind, shares, net := c.kind, c.shares, c.netMills
	if kind == "" {
		kind = "owner"
	}
	if shares == "" {
		shares = `[{"person":"alfa","userId":1,"percent":100}]`
	}
	if net == 0 {
		net = 100_000
	}
	putHubSale(t, s, "9500", "pf-9500", "page-1", "2026-11-18T14:00:00+03:00", net)
	putHubDecision(t, s, 95, strPtr("9500"), "page-1", kind, shares, "active", "2026-11-18T16:00:00+03:00", nil, nil)
	if c.applied != "" {
		execSQL(t, s, `UPDATE hub_sale_decisions SET applied_deliveries = ? WHERE id = 95`, c.applied)
	}
	if c.pending != "" {
		execSQL(t, s, `UPDATE hub_sale_decisions SET pending_deliveries = ? WHERE id = 95`, c.pending)
	}
	if c.appealed != "" {
		execSQL(t, s, `UPDATE hub_sale_decisions SET appealed_persons = ? WHERE id = 95`, c.appealed)
	}
	for i, l := range c.lines {
		id := int64(9600 + i)
		putHubReport(t, s, id, l.shift, 1, l.person, l.date, 1, nil, map[string]int64{"page-1": m(l.amount)})
		putHubLine(t, s, id, 1, "pf-9500", "page-1", net*1000, m(l.amount), 1, 0, 0, nil)
	}
	return s
}

// decisionFlags are the person's hub_decision blockers and hub_decision_pending notes.
func decisionFlags(t *testing.T, b PayoutBrief) (blockers, notes []string) {
	t.Helper()
	for _, fl := range b.Flags {
		switch fl.Kind {
		case "hub_decision":
			if !fl.Blocker {
				t.Fatalf("hub_decision must block: %+v", fl)
			}
			blockers = append(blockers, fl.Text)
		case "hub_decision_pending":
			if fl.Blocker {
				t.Fatalf("hub_decision_pending must not block: %+v", fl)
			}
			if strings.Contains(fl.Text, "—") {
				t.Fatalf("a long dash in the note: %q", fl.Text)
			}
			notes = append(notes, fl.Text)
		}
	}
	return blockers, notes
}

func pendingOf(person, since, reportDate, landsWith string) string {
	rd := "null"
	if reportDate != "" {
		rd = `"` + reportDate + `"`
	}
	return `[{"person":"` + person + `","userId":1,"since":"` + since + `","reportDate":` + rd + `,"landsWith":"` + landsWith + `"}]`
}

// within7d is 18.11 16:00 MSK: two days before deliveryAt.
const within7d = "2026-11-18T13:00:00.000Z"

func TestPrepareHubDecisionDeliveries(t *testing.T) {
	alfaIn := func(shift int64, date, amount string) deliveryLine {
		return deliveryLine{person: "alfa", shift: shift, date: date, amount: amount}
	}
	appliedIn := func(shift string) string {
		return `[{"person":"alfa","reportDate":"2026-11-18","shiftId":` + shift + `}]`
	}
	toBravo := `[{"person":"bravo","userId":2,"percent":100}]`
	cases := []struct {
		name     string
		c        deliveryCase
		blockers []string // each blocker's text in order: parts it holds, split by |
		notes    []string
	}{
		// 1. An open dispute or appeal holds both sides, the one with 0% and nothing counted too.
		{name: "appealed with a zero share and nothing counted blocks",
			c:        deliveryCase{shares: toBravo, appealed: `["alfa","bravo"]`},
			blockers: []string{"спор или апелляция"}},
		{name: "an appeal of others leaves a zero share alone",
			c: deliveryCase{shares: toBravo, appealed: `["bravo","charlie"]`}},
		{name: "appealed blocks even a counted, delivered share",
			c: deliveryCase{appealed: `["alfa"]`, applied: appliedIn("1801"), lines: []deliveryLine{alfaIn(1801, "2026-11-18", "100")},
				pending: "[]"},
			blockers: []string{"спор или апелляция"}},
		// 2. A 0% share the person's report still counts, a refund line too.
		{name: "a zero share counted blocks",
			c:        deliveryCase{shares: toBravo, lines: []deliveryLine{alfaIn(1801, "2026-11-18", "100")}},
			blockers: []string{"доля этому человеку 0%"}},
		{name: "a zero share with a counted refund blocks",
			c:        deliveryCase{shares: toBravo, lines: []deliveryLine{alfaIn(1801, "2026-11-18", "-100")}},
			blockers: []string{"доля этому человеку 0%|-100.00"}},
		// 3. Delivered into a shift: that very shift must count it.
		{name: "applied into the shift that counts it is clear",
			c: deliveryCase{applied: appliedIn("1801"), lines: []deliveryLine{alfaIn(1801, "2026-11-18", "100")}, pending: "[]"}},
		{name: "applied into a shift while another shift counts it blocks",
			c:        deliveryCase{applied: appliedIn("1801"), lines: []deliveryLine{alfaIn(1901, "2026-11-19", "100")}},
			blockers: []string{"доставку в смену 1801|не учитывает"}},
		{name: "applied into a shift that counts nothing blocks",
			c:        deliveryCase{applied: appliedIn("1801")},
			blockers: []string{"доставку в смену 1801|не учитывает"}},
		{name: "applied into a shift that counts a wrong amount blocks",
			c:        deliveryCase{applied: appliedIn("1801"), lines: []deliveryLine{alfaIn(1801, "2026-11-18", "50")}},
			blockers: []string{"доставку в смену 1801|учтено 50.00"}},
		{name: "applied into a shift and counted again elsewhere blocks",
			c: deliveryCase{applied: appliedIn("1801"),
				lines: []deliveryLine{alfaIn(1801, "2026-11-18", "100"), alfaIn(1901, "2026-11-19", "100")}},
			blockers: []string{"учтено 200.00"}},
		// 5. Delivered without a shift: settled by hand, a post day, an older Hub.
		{name: "applied without a shift and nothing counted is clear",
			c: deliveryCase{applied: `[{"person":"alfa","reportDate":"2026-11-18"}]`}},
		// 6–8. The share waits.
		{name: "waiting for the next shift is a note",
			c:     deliveryCase{pending: pendingOf("alfa", within7d, "", "next_shift")},
			notes: []string{"доля 100% (100.00) придёт в следующую смену"}},
		{name: "waiting for a shift after the period is a note, though before today",
			c:     deliveryCase{pending: pendingOf("alfa", within7d, "2026-11-19", "next_shift")},
			notes: []string{"придёт в следующую смену (за 19.11)"}},
		{name: "waiting exactly 7 days is still a note",
			c:     deliveryCase{pending: pendingOf("alfa", "2026-11-13T07:00:00.000Z", "", "next_shift")},
			notes: []string{"придёт в следующую смену"}},
		{name: "waiting for a shift on the period's last day blocks",
			c:        deliveryCase{pending: pendingOf("alfa", within7d, "2026-11-18", "next_shift")},
			blockers: []string{"ждёт сдачи смены за 18.11|по 18.11"}},
		{name: "waiting for a shift inside the period blocks",
			c:        deliveryCase{pending: pendingOf("alfa", within7d, "2026-11-17", "next_shift")},
			blockers: []string{"ждёт сдачи смены за 17.11"}},
		{name: "with nothing to pay a bound shift is a note",
			c:     deliveryCase{alfaPaid: true, pending: pendingOf("alfa", within7d, "2026-11-18", "next_shift")},
			notes: []string{"придёт в следующую смену (за 18.11)"}},
		{name: "waiting for the owner blocks",
			c:        deliveryCase{pending: pendingOf("alfa", within7d, "", "owner")},
			blockers: []string{"сажает владелец"}},
		{name: "waiting for a post blocks",
			c:        deliveryCase{pending: pendingOf("alfa", within7d, "", "post")},
			blockers: []string{"на день поста"}},
		{name: "waiting for somewhere unknown blocks",
			c:        deliveryCase{pending: pendingOf("alfa", within7d, "", "moon")},
			blockers: []string{`не сказал куда ("moon")`}},
		{name: "waiting over 7 days blocks",
			c:        deliveryCase{pending: pendingOf("alfa", "2026-11-13T06:59:00.000Z", "", "next_shift")},
			blockers: []string{"ждёт доставки с 13.11, дольше 7 дней"}},
		{name: "a wait since a time that is not one blocks",
			c:        deliveryCase{pending: pendingOf("alfa", "вчера", "", "next_shift")},
			blockers: []string{`время "вчера" не разобрать`}},
		// 9. No delivery record: as before.
		{name: "an older Hub without the list blocks on a Hub day",
			c:        deliveryCase{},
			blockers: []string{"не учтена в действующем отчёте хаба"}},
		{name: "an empty list blocks on a Hub day",
			c:        deliveryCase{pending: "[]"},
			blockers: []string{"не учтена в действующем отчёте хаба"}},
		{name: "another person's wait does not clear this one",
			c:        deliveryCase{pending: pendingOf("bravo", within7d, "", "next_shift")},
			blockers: []string{"не учтена в действующем отчёте хаба"}},
		// exclude and pot give nobody a share: clear unless counted, as before.
		{name: "pot not counted is clear", c: deliveryCase{kind: "pot", shares: "[]", pending: "[]"}},
		{name: "exclude not counted is clear", c: deliveryCase{kind: "exclude", shares: "[]"}},
		{name: "pot counted blocks",
			c:        deliveryCase{kind: "pot", shares: "[]", lines: []deliveryLine{alfaIn(1801, "2026-11-18", "100")}},
			blockers: []string{"доля этому человеку 0%"}},
		{name: "exclude counted blocks",
			c:        deliveryCase{kind: "exclude", shares: "[]", lines: []deliveryLine{alfaIn(1801, "2026-11-18", "100")}},
			blockers: []string{"доля этому человеку 0%"}},
		{name: "an appealed pot blocks", c: deliveryCase{kind: "pot", shares: "[]", appealed: `["alfa"]`},
			blockers: []string{"спор или апелляция"}},
		// Arbitrary splits: Hub's shares in mills pass the tolerance in the delivered shift.
		{name: "70/30 delivered into the shift is clear",
			c: deliveryCase{shares: `[{"person":"alfa","userId":1,"percent":70},{"person":"bravo","userId":2,"percent":30}]`,
				netMills: 100_010, applied: appliedIn("1801"), lines: []deliveryLine{alfaIn(1801, "2026-11-18", "70.007")}}},
		{name: "34 of 33/33/34 delivered into the shift is clear",
			c: deliveryCase{shares: `[{"person":"alfa","userId":1,"percent":34},{"person":"bravo","userId":2,"percent":33},` +
				`{"person":"charlie","userId":3,"percent":33}]`,
				netMills: 10_010, applied: appliedIn("1801"), lines: []deliveryLine{alfaIn(1801, "2026-11-18", "3.404")}}},
		{name: "33 of 33/33/34 counted a cent over blocks",
			c: deliveryCase{shares: `[{"person":"alfa","userId":1,"percent":33},{"person":"bravo","userId":2,"percent":33},` +
				`{"person":"charlie","userId":3,"percent":34}]`,
				netMills: 10_010, applied: appliedIn("1801"), lines: []deliveryLine{alfaIn(1801, "2026-11-18", "3.313")}},
			blockers: []string{"доля 33% (3.30)|учтено 3.31"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.c.put(t)
			b := prepare(t, s, "alfa", deliveryAt)
			if !tc.c.alfaPaid && (b.Period == nil || b.Period.To != "2026-11-18") {
				t.Fatalf("alfa's period must end on 18.11, before today: %+v", b.Period)
			}
			if tc.c.alfaPaid && b.Period != nil {
				t.Fatalf("alfa paid in full has no period: %+v", b.Period)
			}
			blockers, notes := decisionFlags(t, b)
			check := func(what string, got, want []string) {
				t.Helper()
				if len(got) != len(want) {
					t.Fatalf("%s: got %q, want parts %q", what, got, want)
				}
				for i := range want {
					for _, part := range append(strings.Split(want[i], "|"), "#95") {
						if !strings.Contains(got[i], part) {
							t.Fatalf("%s %d: %q has no %q", what, i, got[i], part)
						}
					}
				}
			}
			check("blockers", blockers, tc.blockers)
			check("notes", notes, tc.notes)
		})
	}
}

// An open dispute or appeal holds both sides: the side the decision gives the sale to is blocked even with its share
// counted and delivered into the right shift.
func TestPrepareHubDecisionAppealHoldsBothSides(t *testing.T) {
	c := deliveryCase{shares: `[{"person":"bravo","userId":2,"percent":100}]`, appealed: `["alfa","bravo"]`, pending: "[]",
		applied: `[{"person":"bravo","reportDate":"2026-11-18","shiftId":1802}]`,
		lines:   []deliveryLine{{person: "bravo", shift: 1802, date: "2026-11-18", amount: "100"}}}
	s := c.put(t)
	for _, slug := range []string{"alfa", "bravo"} {
		blockers, notes := decisionFlags(t, prepare(t, s, slug, deliveryAt))
		if len(blockers) != 1 || !strings.Contains(blockers[0], "спор или апелляция") || len(notes) != 0 {
			t.Fatalf("%s: %q %q", slug, blockers, notes)
		}
	}
	// The dispute settled: the winner's delivered share is clear, the 0% side has nothing to look at.
	execSQL(t, s, `UPDATE hub_sale_decisions SET appealed_persons = '[]' WHERE id = 95`)
	for _, slug := range []string{"alfa", "bravo"} {
		if blockers, notes := decisionFlags(t, prepare(t, s, slug, deliveryAt)); len(blockers)+len(notes) != 0 {
			t.Fatalf("%s after the dispute: %q %q", slug, blockers, notes)
		}
	}
}

// Both sides of a split delivered into their own shifts pass with Hub's shares in mills, and a non-blocking note keeps
// the payout ready.
func TestPrepareHubDecisionSplitDeliveredAndPendingNoteDoesNotBlock(t *testing.T) {
	c := deliveryCase{shares: `[{"person":"alfa","userId":1,"percent":70},{"person":"bravo","userId":2,"percent":30}]`,
		netMills: 100_010, pending: pendingOf("alfa", within7d, "", "next_shift"),
		applied: `[{"person":"bravo","reportDate":"2026-11-18","shiftId":1802}]`,
		lines:   []deliveryLine{{person: "bravo", shift: 1802, date: "2026-11-18", amount: "30.003"}}}
	s := c.put(t)
	ba := prepare(t, s, "alfa", deliveryAt)
	blockers, notes := decisionFlags(t, ba)
	if len(blockers) != 0 || len(notes) != 1 || !strings.Contains(notes[0], "доля 70% (70.01) придёт в следующую смену") {
		t.Fatalf("alfa: %q %q", blockers, notes)
	}
	for _, fl := range ba.Flags {
		if fl.Kind == "hub_decision_pending" && fl.Blocker {
			t.Fatalf("the note counted as a blocker: %+v", ba.Flags)
		}
	}
	bb := prepare(t, s, "bravo", deliveryAt)
	if blockers, notes := decisionFlags(t, bb); len(blockers)+len(notes) != 0 {
		t.Fatalf("bravo: %q %q", blockers, notes)
	}
	// The note alone leaves the blocker count as it was without the decision.
	execSQL(t, s, `UPDATE hub_sale_decisions SET state = 'cancelled' WHERE id = 95`)
	if without := prepare(t, s, "alfa", deliveryAt); without.Blockers != ba.Blockers {
		t.Fatalf("the note changed the blockers: %d with it, %d without", ba.Blockers, without.Blockers)
	}
}
