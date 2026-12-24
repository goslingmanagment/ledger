package payroll

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goslingmanagment/ledger/internal/decisions"
	"github.com/goslingmanagment/ledger/internal/hub"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// hubFlags adds payout prepare flags from Hub's mirrors (decisions, handed-in shift reports, report pages), scoped to
// what can change this person's amount. Runs even when the person has zero balance (Nothing != ""), because a disputed
// line or unapplied Hub decision can still change what they are owed.
//
// Scoped checks (disputed, pending_add, board_post, post_day_add) inspect the payout period, or — when there is no
// period — from the person's last payout (or payroll_reports_from if never paid) through today.
// Active Hub decisions (hub_decision) are searched by state (not applied / not counted) across all sales on or after
// settings.sale_decisions_hub_from, so a late decision for an already-paid period still surfaces. Frozen ledger tables
// (sale_decisions, sale_questions) are never flagged.
func hubFlags(ctx context.Context, q ledger.Querier, b *PayoutBrief, card Person, pages hub.ReportPages, now time.Time, f *flagger) error {
	winFrom, winTo, err := hubFlagWindow(ctx, q, b, ts.Date(now))
	if err != nil {
		return err
	}
	hubFrom, err := HubFrom(ctx, q)
	if err != nil {
		return err
	}
	var own hub.ReportPages // the person's
	hubDays := map[string]bool{}
	for _, p := range pages {
		if p.Person != b.Slug {
			continue
		}
		own = append(own, p)
		if p.Basis == "hub" {
			hubDays[p.Person+"\x00"+p.Date] = true
		}
	}
	isHubBasis, err := hubBasis(ctx, q, hubFrom, hubDays)
	if err != nil {
		return err
	}
	// A pending share bound to a shift is judged against the last day being paid, never against the scoped window
	// (winTo runs through today): a shift after the period does not hold this payout.
	periodTo := ""
	if b.Period != nil {
		periodTo = b.Period.To
	}
	if err := hubDecisionFlags(ctx, q, b.Slug, card, hubFrom, periodTo, now, isHubBasis, f); err != nil {
		return err
	}
	// A sale awaiting authorship after the period's last day does not concern the days being paid.
	authTo := winTo
	if periodTo != "" {
		authTo = periodTo
	}
	if err := hubAuthorshipFlag(ctx, q, b.Slug, winFrom, authTo, f); err != nil {
		return err
	}
	if err := hubDisputedFlags(ctx, q, b.Slug, winFrom, winTo, isHubBasis, f); err != nil {
		return err
	}
	if err := hubPendingAddFlags(ctx, q, b.Slug, winFrom, winTo, isHubBasis, f); err != nil {
		return err
	}
	if err := hubBoardPostFlags(ctx, q, b.Slug, own, hubFrom, winFrom, winTo, f); err != nil {
		return err
	}
	if err := hubNoteFlags(ctx, q, b.Slug, winFrom, winTo, isHubBasis, f); err != nil {
		return err
	}
	if err := hubPostDayAddFlags(ctx, q, b.Slug, own, b.ReportsFrom, hubFrom, winFrom, winTo, f); err != nil {
		return err
	}
	if err := hubClawbackFlags(ctx, q, b, now, f); err != nil {
		return err
	}
	return nil
}

// These homes carry no shares. Match working pages from the people registry, never access grants.
// A warning, never a blocker: a shared working page's pending sale may be anyone's, so it must not hold this payout.
func hubAuthorshipFlag(ctx context.Context, q ledger.Querier, slug, from, to string, f *flagger) error {
	var count, mills int64
	err := q.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(json_extract(payload,'$.netMills')),0)
        FROM hub_sale_homes
        WHERE retracted=0 AND json_extract(payload,'$.home')='unknown'
          AND json_extract(payload,'$.reason')='authors_pending'
          AND date(json_extract(payload,'$.occurredAt'), '+3 hours') BETWEEN ? AND ?
          AND json_extract(payload,'$.pageLabel') IN (
              SELECT w.value FROM hub_people p, json_each(p.working_pages) w WHERE p.code=?
          )`, from, to, slug).Scan(&count, &mills)
	if err != nil {
		return err
	}
	if count > 0 {
		noun, verb := "продаж", "ждут"
		if count%100 < 11 || count%100 > 14 {
			switch count % 10 {
			case 1:
				noun, verb = "продажа", "ждёт"
			case 2, 3, 4:
				noun = "продажи"
			}
		}
		f.add("authors_pending", false, "%d %s на $%s %s проверки авторства", count, noun, money.Micros(mills*1000).Cents(), verb)
	}
	return nil
}

// hubClawbackFlags surfaces pending owner chargeback decisions, applying problems, and snapshot staleness.
// Inactive (zero blockers) while Hub has not yet served the snapshot (state new/absent).
func hubClawbackFlags(ctx context.Context, q ledger.Querier, b *PayoutBrief, now time.Time, f *flagger) error {
	st, err := hub.ReadClawbacksStatus(ctx, q)
	if err != nil {
		return err
	}
	if !st.Active() {
		return nil
	}
	// Hub unlocks the copy once this rev reaches its own: only a rev the books have taken counts (Hub's rev may also
	// go down, hence min).
	b.Chargebacks = &PrepareChargebacks{Rev: min(st.Rev, st.AppliedRev)}
	if prob := st.Problem(now); prob != "" {
		f.add("hub_chargebacks", true, "%s", prob)
	}
	for _, p := range st.Pending {
		if p.Person != b.Slug {
			continue
		}
		f.add("hub_chargeback", true, "чарджбэк #%d за %s (%s, база %s) ждёт решения владельца в хабе",
			p.ReversalID, ddmm(p.ReportDate), p.PageLabel, money.Micros(p.CountedBaseMills*1000).Cents())
	}
	rows, err := q.QueryContext(ctx, `SELECT reversal_id, report_date, page_label, problem
		FROM hub_clawbacks
		WHERE person = ? AND target = 'person' AND state = 'active' AND problem NOT IN ('', 'change_dismissed')
		ORDER BY report_date, id`, b.Slug)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var revID int64
		var reportDate, pageLabel, problem string
		if err := rows.Scan(&revID, &reportDate, &pageLabel, &problem); err != nil {
			return err
		}
		f.add("hub_chargeback_applying", true, "вычет по чарджбэку #%d за %s (%s) ещё не проведён (%s)",
			revID, ddmm(reportDate), pageLabel, problem)
	}
	return rows.Err()
}

// hubFlagWindow is the date window for scoped Hub checks: the payout period (extended through today so zero-amount
// shifts with disputed lines or pending adds after the last positive unpaid day are still checked), or when there is
// no period, from the person's last payout (or payroll_reports_from if never paid) through today.
func hubFlagWindow(ctx context.Context, q ledger.Querier, b *PayoutBrief, today string) (from, to string, err error) {
	if b.Period != nil {
		return b.Period.From, max(b.Period.To, today), nil
	}
	payouts, err := personPayouts(ctx, q, b.Slug)
	if err != nil {
		return "", "", err
	}
	if len(payouts) > 0 {
		return payouts[len(payouts)-1].Date, today, nil
	}
	return b.ReportsFrom, today, nil
}

type hubDecisionRow struct {
	id                   int64
	txRef                string
	pageLabel            string
	kind                 string
	sharesRaw            string
	saidAt               string
	decidedAt            string
	appliedPerson        string
	appliedReportDate    string
	appliedDeliveriesRaw string
	pendingDeliveriesRaw sql.NullString // NULL — a Hub that does not send pendingDeliveries
	appealedPersonsRaw   string
}

type hubSaleInfo struct {
	day       string
	netMicros int64
	netKnown  bool
	page      string
	refs      hub.SaleRefs
}

type countedSaleLine struct {
	amount int64
	net    int64
	// byShift is the amount counted in each Hub shift's current report (hub_shift_reports.shift_id).
	byShift map[int64]int64
}

// pendingWait is how long a share may wait for the recipient's next shift before it holds the payout.
const pendingWait = 7 * 24 * time.Hour

// hubDecisionFlags checks active owner, split, exclude and pot decisions from the switch day where this
// person's expected share is not counted (or where this person's current Hub report still counts a sale awarded to
// somebody else). Searched by state, not restricted to the payout window, so late decisions on already-paid periods
// still block.
//
// For each decision, in this order:
//  1. the person is in an open dispute or appeal about the sale (appealed_persons): blocks, even with a 0% share;
//  2. a 0% share (pot and exclude give nobody a share) that the person's Hub report still counts: blocks;
//  3. Hub delivered the share into a shift (appliedDeliveries[].shiftId): that shift's current report must count it
//     at the expected amount, or it blocks, whatever other reports count;
//  4. the counted amount matches the share: clear; a wrong non-zero amount blocks;
//  5. Hub delivered the share without a shift (settled by hand, a post day, an older Hub): clear;
//  6. the share waits (pendingDeliveries) for anything but the next shift, or longer than 7 days: blocks;
//  7. it waits for an open shift dated within the period being paid (periodTo): blocks;
//  8. it waits for the next shift: a note, not a blocker;
//  9. no delivery record (declined, lost, or pending_deliveries NULL from an older Hub): blocks as before.
func hubDecisionFlags(ctx context.Context, q ledger.Querier, slug string, card Person, hubFrom, periodTo string, now time.Time,
	isHubBasis func(string, string) bool, f *flagger) error {
	decisionsFrom, err := decisions.HubFrom(ctx, q)
	if err != nil || decisionsFrom == "" {
		return err
	}
	userIDs, err := personHubUserIDs(ctx, q, slug, card)
	if err != nil {
		return err
	}
	rows, err := q.QueryContext(ctx, `SELECT id, COALESCE(transaction_ref, ''), COALESCE(page_label, ''), kind, shares,
		COALESCE(said_at, ''), COALESCE(decided_at, ''), COALESCE(applied_person, ''), COALESCE(applied_report_date, ''),
		COALESCE(applied_deliveries, '[]'), pending_deliveries, COALESCE(appealed_persons, '[]')
		FROM hub_sale_decisions WHERE state = ? AND kind IN (?, ?, ?, ?) ORDER BY id`,
		hub.SaleDecisionActive, hub.SaleDecisionOwner, hub.SaleDecisionSplit, hub.SaleDecisionExclude, hub.SaleDecisionPot)
	if err != nil {
		return err
	}
	var list []hubDecisionRow
	for rows.Next() {
		var d hubDecisionRow
		if err := rows.Scan(&d.id, &d.txRef, &d.pageLabel, &d.kind, &d.sharesRaw, &d.saidAt, &d.decidedAt,
			&d.appliedPerson, &d.appliedReportDate, &d.appliedDeliveriesRaw, &d.pendingDeliveriesRaw, &d.appealedPersonsRaw); err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}

	// Counted non-disputed lines of this person's current valid Hub-basis reports, plus the days they handed in a valid
	// Hub report (so even a zero-page Hub report on/after hubFrom counts as a Hub-basis day).
	countedLines, hubReportDays, err := personCountedHubLines(ctx, q, slug, hubFrom)
	if err != nil {
		return err
	}
	hubDayOf := func(day string) bool {
		if hubFrom == "" || day < hubFrom {
			return false
		}
		return isHubBasis(slug, day) || hubReportDays[day]
	}
	refs := make([]string, len(list))
	for i, d := range list {
		refs[i] = d.txRef
	}
	sales, err := lookupHubSales(ctx, q, refs)
	if err != nil {
		return err
	}

	for _, d := range list {
		var shares []hub.SaleDecisionShare
		if err := json.Unmarshal([]byte(d.sharesRaw), &shares); err != nil {
			return fmt.Errorf("hub_sale_decisions %d: shares: %w", d.id, err)
		}
		var appealedPersons []string
		if err := json.Unmarshal([]byte(d.appealedPersonsRaw), &appealedPersons); err != nil {
			return fmt.Errorf("hub_sale_decisions %d: appealed_persons: %w", d.id, err)
		}
		appealed := slices.Contains(appealedPersons, slug)
		myPercent := 0
		for _, sh := range shares {
			if d.kind == hub.SaleDecisionPot || d.kind == hub.SaleDecisionExclude || sh.Percent <= 0 {
				continue
			}
			if sh.Person != nil && *sh.Person != "" {
				if *sh.Person == slug {
					myPercent += sh.Percent
				}
			} else if sh.UserID > 0 && userIDs[sh.UserID] {
				myPercent += sh.Percent
			}
		}
		// Fast path for decisions that give this person nothing and no open dispute: only relevant if their Hub-basis
		// report still counts it.
		if myPercent == 0 && !appealed && (d.txRef == "" || len(countedLines) == 0) {
			continue
		}

		info := sales[d.txRef]
		refA, refB := info.refs.Either()
		var countedMicros, lineNet int64
		if d.txRef != "" && len(countedLines) > 0 {
			if c, ok := countedLines[refA]; ok {
				countedMicros += c.amount
				lineNet = c.net
			}
			if refB != refA {
				if c, ok := countedLines[refB]; ok {
					countedMicros += c.amount
					if lineNet == 0 {
						lineNet = c.net
					}
				}
			}
		}
		countedInShift := func(shift int64) int64 {
			if d.txRef == "" {
				return 0
			}
			n := countedLines[refA].byShift[shift]
			if refB != refA {
				n += countedLines[refB].byShift[shift]
			}
			return n
		}

		saleDay := info.day
		if saleDay == "" {
			saleDay = mskDayOf(d.saidAt)
		}
		if saleDay == "" {
			saleDay = mskDayOf(d.decidedAt)
		}
		if !decisions.HubRules(decisionsFrom, saleDay) {
			continue
		}

		netMicros := info.netMicros
		if !info.netKnown {
			netMicros = lineNet
		}
		page := d.pageLabel
		if page == "" {
			page = info.page
		}
		about := decisionSaleDesc(d.txRef, saleDay, page)

		// 1. An open dispute or appeal holds the payout of both sides, the side with 0% too.
		if appealed {
			f.add("hub_decision", true, "решение хаба #%d (%s): по продаже открыт спор или апелляция с участием этого человека, "+
				"выплату держать до решения в хабе", d.id, about)
			continue
		}
		// 2. A 0% share: clear unless the person's Hub report still counts the sale (a refund line too).
		if myPercent == 0 {
			if countedMicros == 0 {
				continue
			}
			f.add("hub_decision", true, "решение хаба #%d (%s): доля этому человеку 0%%, но действующий отчёт хаба считает %s",
				d.id, about, money.Micros(countedMicros).Cents())
			continue
		}

		var appliedDeliveries []hub.SaleDecisionApplied
		if d.appliedDeliveriesRaw != "" && d.appliedDeliveriesRaw != "[]" {
			if err := json.Unmarshal([]byte(d.appliedDeliveriesRaw), &appliedDeliveries); err != nil {
				return fmt.Errorf("hub_sale_decisions %d: applied_deliveries: %w", d.id, err)
			}
		}
		var myApplied *hub.SaleDecisionApplied
		for i, del := range appliedDeliveries {
			if del.Person != nil && *del.Person == slug {
				myApplied = &appliedDeliveries[i]
				break
			}
		}
		var myPending *hub.SaleDecisionPending
		if d.pendingDeliveriesRaw.Valid {
			var pending []hub.SaleDecisionPending
			if err := json.Unmarshal([]byte(d.pendingDeliveriesRaw.String), &pending); err != nil {
				return fmt.Errorf("hub_sale_decisions %d: pending_deliveries: %w", d.id, err)
			}
			for i, p := range pending {
				if p.Person != nil && *p.Person == slug {
					myPending = &pending[i]
					break
				}
			}
		}

		netKnown := info.netKnown || lineNet != 0
		expectedMicros := netMicros/100*int64(myPercent) + (netMicros%100)*int64(myPercent)/100
		countedOK := d.txRef != "" && shareCounted(countedMicros, expectedMicros, netKnown)
		hubDay := hubDayOf(saleDay)
		shareText := fmt.Sprintf("доля %d%%", myPercent)
		if netKnown {
			shareText = fmt.Sprintf("доля %d%% (%s)", myPercent, money.Micros(expectedMicros).Cents())
		}

		// 3. Delivered into a shift: that shift's report must count it, whatever else counts the sale.
		if myApplied != nil && myApplied.ShiftID != nil {
			shift := *myApplied.ShiftID
			inShift := countedInShift(shift)
			if d.txRef == "" || !shareCounted(inShift, expectedMicros, netKnown) {
				why := "действующий отчёт этой смены её не учитывает"
				if inShift != 0 {
					why = "а в действующем отчёте этой смены учтено " + money.Micros(inShift).Cents()
				}
				f.add("hub_decision", true, "решение хаба #%d (%s): %s, хаб отметил доставку в смену %d, %s",
					d.id, about, shareText, shift, why)
				continue
			}
		}
		// 4. Counted: the amount must be the share.
		if countedOK {
			continue
		}
		if countedMicros == 0 {
			// 5. Delivered without a shift: the owner settled it by hand, a post day, or an older Hub.
			if (myApplied != nil && myApplied.ShiftID == nil) || d.appliedPerson == slug {
				continue
			}
			// 6–8. The share still waits to land.
			if myPending != nil {
				why, blocks := pendingVerdict(*myPending, periodTo, now)
				if blocks {
					f.add("hub_decision", true, "решение хаба #%d (%s): %s %s", d.id, about, shareText, why)
				} else {
					f.add("hub_decision_pending", false, "решение хаба #%d (%s): %s %s", d.id, about, shareText, why)
				}
				continue
			}
			// On a post-basis day, legacy single-receipt decisions without appliedDeliveries fall back to applied_person /
			// applied_report_date.
			if !hubDay && len(appliedDeliveries) == 0 && (d.appliedPerson != "" || d.appliedReportDate != "") {
				continue
			}
		}

		// 9. No delivery record: as conservative as before.
		var why string
		switch {
		case countedMicros != 0:
			why = fmt.Sprintf("в действующем отчёте хаба учтено %s", money.Micros(countedMicros).Cents())
		case hubDay:
			why = "не учтена в действующем отчёте хаба"
		default:
			why = "нет отметки применения в хабе"
		}
		f.add("hub_decision", true, "решение хаба #%d (%s): %s — %s", d.id, about, shareText, why)
	}
	return nil
}

// pendingVerdict judges a share that waits to land (steps 6–8 of hubDecisionFlags): what to say after the share, and
// whether it holds the payout. Only a share bound for the person's next shift, waiting at most 7 days, and not for an
// open shift dated within the period being paid lets the payout go.
func pendingVerdict(p hub.SaleDecisionPending, periodTo string, now time.Time) (string, bool) {
	switch p.LandsWith {
	case hub.SaleLandsNextShift:
	case hub.SaleLandsOwner:
		return "ждёт доставки, сажает владелец (человек ушёл или долю держит владелец): решить в хабе", true
	case hub.SaleLandsPost:
		return "ждёт доставки на день поста: сверить с постом и отметить в хабе", true
	default:
		return fmt.Sprintf("ждёт доставки, хаб не сказал куда (%q): решить в хабе", p.LandsWith), true
	}
	since, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(p.Since))
	if err != nil {
		if since, err = ts.Parse(strings.TrimSpace(p.Since)); err != nil {
			return fmt.Sprintf("ждёт доставки, время %q не разобрать: решить в хабе", p.Since), true
		}
	}
	if now.Sub(since) > pendingWait {
		return fmt.Sprintf("ждёт доставки с %s, дольше 7 дней: решить в хабе", ddmm(ts.Date(since))), true
	}
	if p.ReportDate != nil && *p.ReportDate != "" && periodTo != "" && *p.ReportDate <= periodTo {
		return fmt.Sprintf("ждёт сдачи смены за %s, она внутри оплачиваемого периода (по %s): сначала сдать смену",
			ddmm(*p.ReportDate), ddmm(periodTo)), true
	}
	if p.ReportDate != nil && *p.ReportDate != "" {
		return fmt.Sprintf("придёт в следующую смену (за %s)", ddmm(*p.ReportDate)), false
	}
	return "придёт в следующую смену", false
}

// hubDisputedFlags flags every disputed line (disputed = 1, even with zero amount or NULL claimed_micros) in this
// person's active non-problem Hub shift reports within the window.
func hubDisputedFlags(ctx context.Context, q ledger.Querier, slug, winFrom, winTo string, isHubBasis func(string, string) bool, f *flagger) error {
	rows, err := q.QueryContext(ctx, `SELECT r.id, r.report_date, l.transaction_ref, l.page_label, l.net_micros, l.amount_micros, l.claimed_micros
		FROM hub_shift_report_lines l JOIN hub_shift_reports r ON r.id = l.report_id
		WHERE r.person = ? AND r.current = 1 AND r.problem IS NULL AND l.disputed = 1
		  AND r.report_date >= ? AND r.report_date <= ?
		ORDER BY r.report_date, r.id, l.seq`, slug, winFrom, winTo)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var reportID, netMicros, amountMicros int64
		var reportDate, txRef, pageLabel string
		var claimed sql.NullInt64
		if err := rows.Scan(&reportID, &reportDate, &txRef, &pageLabel, &netMicros, &amountMicros, &claimed); err != nil {
			return err
		}
		if !isHubBasis(slug, reportDate) {
			continue
		}
		if claimed.Valid {
			f.add("disputed", true, "спорная продажа %s за %s (%s, версия %d): заявлено %s, в отчёте хаба учтено %s — решить спор в хабе",
				txRef, ddmm(reportDate), pageLabel, reportID, money.Micros(claimed.Int64).Cents(), money.Micros(amountMicros).Cents())
		} else {
			f.add("disputed", true, "спорная продажа %s за %s (%s, версия %d): в отчёте хаба учтено %s (нетто %s) — решить спор в хабе",
				txRef, ddmm(reportDate), pageLabel, reportID, money.Micros(amountMicros).Cents(), money.Micros(netMicros).Cents())
		}
	}
	return rows.Err()
}

// hubPendingAddFlags flags pending off-platform adds (hub_shift_report_adds.state = 'pending') in this person's active
// Hub shift reports without problem within the window.
func hubPendingAddFlags(ctx context.Context, q ledger.Querier, slug, winFrom, winTo string, isHubBasis func(string, string) bool, f *flagger) error {
	rows, err := q.QueryContext(ctx, `SELECT r.id, r.report_date, a.hub_id, a.amount_micros, a.what_for, COALESCE(a.page_label, '')
		FROM hub_shift_report_adds a JOIN hub_shift_reports r ON r.id = a.report_id
		WHERE r.person = ? AND r.current = 1 AND r.problem IS NULL AND a.state = 'pending'
		  AND r.report_date >= ? AND r.report_date <= ?
		ORDER BY r.report_date, r.id, a.seq`, slug, winFrom, winTo)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var reportID, hubID, amountMicros int64
		var reportDate, whatFor, pageLabel string
		if err := rows.Scan(&reportID, &reportDate, &hubID, &amountMicros, &whatFor, &pageLabel); err != nil {
			return err
		}
		if !isHubBasis(slug, reportDate) {
			continue
		}
		what := ""
		if strings.TrimSpace(whatFor) != "" {
			what = " («" + strings.TrimSpace(whatFor) + "»)"
		}
		page := ""
		if pageLabel != "" {
			page = ", " + pageLabel
		}
		f.add("pending_add", true, "«мимо площадки» #%d за %s на %s%s (версия %d%s) ждёт подтверждения владельца в хабе",
			hubID, ddmm(reportDate), money.Micros(amountMicros).Cents(), what, reportID, page)
	}
	return rows.Err()
}

// hubBoardPostFlags adds informational (non-blocking) flags when a Telegram post on a Hub/board-basis day differs from
// the counted Hub shift report — including blocked posts excluded from v_report_pages whose parsed amounts differ from
// hub_micros (or cannot be parsed). A board day with no post at all is normal and produces no flag. own are the person's
// rows of v_report_pages.
func hubBoardPostFlags(ctx context.Context, q ledger.Querier, slug string, own hub.ReportPages, hubFrom, winFrom, winTo string, f *flagger) error {
	var list hub.ReportPages
	hasPost := map[[2]string]bool{}
	hubByDayPage := map[[2]string]int64{}
	hubDays := map[string]bool{}
	for _, r := range own {
		if r.Basis != "hub" || r.HubState == "" || r.Date < winFrom || r.Date > winTo {
			continue
		}
		if r.Posted.Valid {
			hasPost[[2]string{r.Date, ledger.Slug(r.Model)}] = true
		}
		if r.Hub.Valid {
			hubByDayPage[[2]string{r.Date, r.Page}] = r.Hub.Int64
			hubDays[r.Date] = true
		}
		list = append(list, r)
	}

	var dates []string
	diffs := map[string][]string{}
	addDiff := func(date, text string) {
		if _, ok := diffs[date]; !ok {
			dates = append(dates, date)
		}
		diffs[date] = append(diffs[date], text)
	}
	for _, r := range list {
		switch r.HubState {
		case "hub_changed":
			addDiff(r.Date, fmt.Sprintf("%s: пост %s, хаб %s", r.Page, money.Micros(r.Posted.Int64).Cents(), money.Micros(r.Hub.Int64).Cents()))
		case "hub_missing":
			if r.Posted.Valid && r.Posted.Int64 != 0 {
				addDiff(r.Date, fmt.Sprintf("%s: пост %s, в хабе нет", r.Page, money.Micros(r.Posted.Int64).Cents()))
			}
		case "hub_only":
			if hasPost[[2]string{r.Date, ledger.Slug(r.Model)}] && r.Hub.Valid && r.Hub.Int64 != 0 {
				addDiff(r.Date, fmt.Sprintf("%s: в посте нет, хаб %s", r.Page, money.Micros(r.Hub.Int64).Cents()))
			}
		}
	}
	for _, date := range dates {
		f.add("board_post", false, "пост за %s расходится с отчётом хаба (начислено по отчёту хаба): %s", ddmm(date), strings.Join(diffs[date], "; "))
	}

	// Blocked current posts are excluded from v_report_pages, so inspect them directly against hub_micros on Hub days.
	if hubFrom == "" || len(hubDays) == 0 {
		return nil
	}
	bRows, err := q.QueryContext(ctx, `SELECT p.id, p.report_date, p.flags,
		COALESCE((SELECT json_group_array(json_array(COALESCE(pp.page_label, ''), pp.amount_micros))
		  FROM shift_report_post_pages pp WHERE pp.post_id = p.id AND pp.in_shift = 1), '[]')
		FROM shift_report_posts p
		WHERE p.current = 1 AND p.person = ? AND p.report_date >= ? AND p.report_date >= ? AND p.report_date <= ?
		  AND EXISTS (SELECT 1 FROM json_each(p.flags) f
		    WHERE f.value IN ('unknown_author','no_date','sum_mismatch','date_mismatch','parse_error'))
		ORDER BY p.report_date, p.id`, slug, hubFrom, winFrom, winTo)
	if err != nil {
		return err
	}
	defer bRows.Close()
	for bRows.Next() {
		var postID int64
		var date, flagsRaw, pagesRaw string
		if err := bRows.Scan(&postID, &date, &flagsRaw, &pagesRaw); err != nil {
			return err
		}
		if !hubDays[date] {
			continue
		}
		var pages [][]any
		_ = json.Unmarshal([]byte(pagesRaw), &pages)
		postSums := map[string]int64{}
		var pageOrder []string
		for _, pg := range pages {
			if len(pg) != 2 {
				continue
			}
			label, _ := pg[0].(string)
			amtFloat, _ := pg[1].(float64)
			if label == "" {
				continue
			}
			if _, seen := postSums[label]; !seen {
				pageOrder = append(pageOrder, label)
			}
			postSums[label] += int64(amtFloat)
		}
		if len(pageOrder) == 0 {
			f.add("board_post", false, "пост #%d за %s с блокирующей пометкой (не разобран; начислено по отчёту хаба)", postID, ddmm(date))
			continue
		}
		var bDiffs []string
		for _, label := range pageOrder {
			pAmt := postSums[label]
			hAmt, hasHub := hubByDayPage[[2]string{date, label}]
			if !hasHub {
				if pAmt != 0 {
					bDiffs = append(bDiffs, fmt.Sprintf("%s: пост %s, в хабе нет", label, money.Micros(pAmt).Cents()))
				}
			} else if abs(pAmt-hAmt) > 5_000 {
				bDiffs = append(bDiffs, fmt.Sprintf("%s: пост %s, хаб %s", label, money.Micros(pAmt).Cents(), money.Micros(hAmt).Cents()))
			}
		}
		if len(bDiffs) > 0 {
			f.add("board_post", false, "заблокированный пост #%d за %s расходится с отчётом хаба (начислено по отчёту хаба): %s",
				postID, ddmm(date), strings.Join(bDiffs, "; "))
		}
	}
	return bRows.Err()
}

// hubNoteFlags adds informational (non-blocking) flags for non-empty report comments and line notes in active
// Hub-basis shift reports within the payout window.
func hubNoteFlags(ctx context.Context, q ledger.Querier, slug, winFrom, winTo string, isHubBasis func(string, string) bool, f *flagger) error {
	rows, err := q.QueryContext(ctx, `SELECT id, report_date, comment
		FROM hub_shift_reports
		WHERE person = ? AND current = 1 AND problem IS NULL AND trim(comment) <> ''
		  AND report_date >= ? AND report_date <= ?
		ORDER BY report_date, id`, slug, winFrom, winTo)
	if err != nil {
		return err
	}
	for rows.Next() {
		var reportID int64
		var date, comment string
		if err := rows.Scan(&reportID, &date, &comment); err != nil {
			rows.Close()
			return err
		}
		if !isHubBasis(slug, date) {
			continue
		}
		f.add("hub_note", false, "комментарий в отчёте хаба за %s (версия %d): %s", ddmm(date), reportID, clipNote(comment))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	lRows, err := q.QueryContext(ctx, `SELECT r.id, r.report_date, l.transaction_ref, l.page_label, l.note
		FROM hub_shift_report_lines l JOIN hub_shift_reports r ON r.id = l.report_id
		WHERE r.person = ? AND r.current = 1 AND r.problem IS NULL
		  AND l.note IS NOT NULL AND trim(l.note) <> ''
		  AND r.report_date >= ? AND r.report_date <= ?
		ORDER BY r.report_date, r.id, l.seq`, slug, winFrom, winTo)
	if err != nil {
		return err
	}
	defer lRows.Close()
	for lRows.Next() {
		var reportID int64
		var date, txRef, pageLabel, note string
		if err := lRows.Scan(&reportID, &date, &txRef, &pageLabel, &note); err != nil {
			return err
		}
		if !isHubBasis(slug, date) {
			continue
		}
		f.add("hub_note", false, "заметка к продаже %s за %s (%s, версия %d): %s", txRef, ddmm(date), pageLabel, reportID, clipNote(note))
	}
	return lRows.Err()
}

func clipNote(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > 160 {
		return string(runes[:159]) + "…"
	}
	return s
}

// hubPostDayAddFlags adds informational (non-blocking) flags when a Hub shift report's added sale line («долёт»,
// added = 1) names a sale from a day paid by post (basis = 'post'), reminding to verify it against the post. own are the
// person's rows of v_report_pages.
func hubPostDayAddFlags(ctx context.Context, q ledger.Querier, slug string, own hub.ReportPages, reportsFrom, hubFrom, winFrom, winTo string, f *flagger) error {
	if hubFrom == "" {
		return nil
	}
	rows, err := q.QueryContext(ctx, `SELECT r.id, r.report_date, l.transaction_ref, l.page_label, l.amount_micros
		FROM hub_shift_report_lines l JOIN hub_shift_reports r ON r.id = l.report_id
		WHERE r.person = ? AND r.current = 1 AND r.problem IS NULL
		  AND l.added = 1 AND l.counted = 1 AND l.amount_micros <> 0
		  AND r.report_date >= ? AND r.report_date >= ? AND r.report_date <= ?
		ORDER BY r.report_date, r.id, l.seq`, slug, hubFrom, winFrom, winTo)
	if err != nil {
		return err
	}
	type addLine struct {
		reportID     int64
		reportDate   string
		txRef        string
		pageLabel    string
		amountMicros int64
	}
	var adds []addLine
	for rows.Next() {
		var a addLine
		if err := rows.Scan(&a.reportID, &a.reportDate, &a.txRef, &a.pageLabel, &a.amountMicros); err != nil {
			rows.Close()
			return err
		}
		adds = append(adds, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(adds) == 0 {
		return err
	}

	postDays := map[string]bool{}
	for _, p := range own {
		if p.Basis == "post" && p.Posted.Valid && p.Posted.Int64 != 0 && p.Date >= reportsFrom {
			postDays[p.Date] = true
		}
	}
	if len(postDays) == 0 {
		return nil
	}

	refs := make([]string, len(adds))
	for i, a := range adds {
		refs[i] = a.txRef
	}
	sales, err := lookupHubSales(ctx, q, refs)
	if err != nil {
		return err
	}
	for _, a := range adds {
		info := sales[a.txRef]
		if info.day == "" || !postDays[info.day] {
			continue
		}
		f.add("post_day_add", false, "добавка в отчёте хаба за %s (версия %d): продажа %s от %s (%s, %s) — день %s оплачен по посту, сверить с постом",
			ddmm(a.reportDate), a.reportID, a.txRef, ddmm(info.day), a.pageLabel, money.Micros(a.amountMicros).Cents(), ddmm(info.day))
	}
	return nil
}

// personHubUserIDs collects Hub user IDs known for this person from card aliases ("hub:<id>") and hub_people.logins.
func personHubUserIDs(ctx context.Context, q ledger.Querier, slug string, card Person) (map[int64]bool, error) {
	out := map[int64]bool{}
	for _, a := range card.Aliases {
		if raw, ok := strings.CutPrefix(strings.TrimSpace(a), "hub:"); ok {
			if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
				out[id] = true
			}
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(logins, '[]') FROM hub_people WHERE code = ?`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var ids []int64
		if json.Unmarshal([]byte(raw), &ids) == nil {
			for _, id := range ids {
				if id > 0 {
					out[id] = true
				}
			}
		}
	}
	return out, rows.Err()
}

// personCountedHubLines reads the counted, non-disputed lines of this person's current valid Hub-basis reports
// (report_date >= hubFrom), summed per sale and per Hub shift, and the set of dates of their current valid Hub-basis
// reports.
func personCountedHubLines(ctx context.Context, q ledger.Querier, slug, hubFrom string) (map[string]countedSaleLine, map[string]bool, error) {
	lines := map[string]countedSaleLine{}
	days := map[string]bool{}
	if hubFrom == "" {
		return lines, days, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT report_date FROM hub_shift_reports
		WHERE person = ? AND current = 1 AND problem IS NULL AND report_date >= ?`, slug, hubFrom)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			rows.Close()
			return nil, nil, err
		}
		days[day] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = q.QueryContext(ctx, `SELECT l.transaction_ref, r.shift_id, SUM(l.amount_micros), MAX(l.net_micros)
		FROM hub_shift_report_lines l JOIN hub_shift_reports r ON r.id = l.report_id
		WHERE r.person = ? AND r.current = 1 AND r.problem IS NULL
		  AND r.report_date >= ?
		  AND l.counted = 1 AND l.disputed = 0 AND l.amount_micros <> 0
		GROUP BY l.transaction_ref, r.shift_id`, slug, hubFrom)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref string
		var shift, amount, net int64
		if err := rows.Scan(&ref, &shift, &amount, &net); err != nil {
			return nil, nil, err
		}
		c, seen := lines[ref]
		if !seen {
			c = countedSaleLine{net: net, byShift: map[int64]int64{}}
		}
		c.amount += amount
		c.net = max(c.net, net)
		c.byShift[shift] += amount
		lines[ref] = c
	}
	return lines, days, rows.Err()
}

// lookupHubSales resolves both references of each sale (hub.SaleRefsOfMany) and reads its Moscow day, net, and page from
// hub_sales, falling back to hub_transactions, by the reference given; "" is left out.
func lookupHubSales(ctx context.Context, q ledger.Querier, given []string) (map[string]hubSaleInfo, error) {
	known, err := hub.SaleRefsOfMany(ctx, q, given)
	if err != nil {
		return nil, err
	}
	out := map[string]hubSaleInfo{}
	var asked [][4]string // the reference given, either of the sale's, Hub's
	for ref, refs := range known {
		out[ref] = hubSaleInfo{refs: refs}
		refA, refB := refs.Either()
		asked = append(asked, [4]string{ref, refA, refB, refs.Hub()})
	}
	raw, err := json.Marshal(asked)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `WITH g AS (SELECT value->>0 AS ref, value->>1 AS a, value->>2 AS b, value->>3 AS hub FROM json_each(?)),
		sales AS (SELECT g.ref, (SELECT s.rowid FROM hub_sales s WHERE s.transaction_ref IN (g.a, g.b)
			ORDER BY s.transaction_ref = g.hub DESC LIMIT 1) AS sale, g.a, g.b, g.hub FROM g)
		SELECT sales.ref, s.occurred_at, s.net_mills, s.page_label FROM sales JOIN hub_sales s ON s.rowid = sales.sale
		UNION ALL
		SELECT sales.ref, t.occurred_at, t.net_mills, t.page_label FROM sales JOIN hub_transactions t ON t.rowid = (
			SELECT x.rowid FROM hub_transactions x WHERE x.key = sales.a OR x.ref = sales.a OR x.key = sales.b OR x.ref = sales.b
			ORDER BY x.key = sales.hub DESC, x.updated_at DESC, x.page_label LIMIT 1)
		WHERE sales.sale IS NULL`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref, at, page string
		var netMills sql.NullInt64
		if err := rows.Scan(&ref, &at, &netMills, &page); err != nil {
			return nil, err
		}
		info := out[ref]
		info.day, info.netMicros, info.page, info.netKnown = mskDayOf(at), netMills.Int64*1000, page, netMills.Valid
		out[ref] = info
	}
	return out, rows.Err()
}

// shareCounted reports whether countedMicros matches the expected percent of netMicros (within half a cent to allow
// mill/cent rounding on splits). A known zero net has a zero expected share.
func shareCounted(countedMicros, expected int64, known bool) bool {
	if !known {
		return countedMicros != 0
	}
	if countedMicros == 0 || expected == 0 {
		return countedMicros == expected
	}
	return abs(countedMicros-expected) <= 5_000
}

func mskDayOf(at string) string {
	at = strings.TrimSpace(at)
	if at == "" {
		return ""
	}
	if t, err := ts.Parse(at); err == nil {
		return ts.Date(t)
	}
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		return ts.Date(t)
	}
	if len(at) >= 10 {
		return at[:10]
	}
	return ""
}

func decisionSaleDesc(txRef, saleDay, page string) string {
	var parts []string
	if txRef != "" {
		parts = append(parts, "продажа "+txRef)
	} else {
		parts = append(parts, "без привязанной продажи")
	}
	if saleDay != "" {
		parts[0] += " от " + ddmm(saleDay)
	}
	if page != "" {
		parts = append(parts, page)
	}
	return strings.Join(parts, ", ")
}
