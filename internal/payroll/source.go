package payroll

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/goslingmanagment/ledger/internal/hub"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// A source after the sheets accrues a person's days from a switch day on; the sheet becomes a mirror for them. There
// are two: Hub's facts (L4, settings.payroll_facts_from, factPlan) and the shift reports (R2, settings.payroll_reports_from,
// reportPlan). At most one is on. Both share how the books follow them (reconcileAccruals): the days the source wants are
// posted on the person's tab of the model with the source in the source_key, a day it cannot answer for keeps what is
// posted (holds) and stands in «не занесено» as unknown with the reason (marks), and what no tab takes is listed
// (lost). The reports add one rule the facts never had: a day a payout reached does not change by itself. Inside the
// reports a day may accrue from the report handed in in Hub instead of the post (settings.payroll_basis_hub_from, the
// third case of the guard): only with the reports on, never before them.

// SettingReportsFrom is the first Moscow day accrued from the shift reports; empty or absent — not from them.
const SettingReportsFrom = "payroll_reports_from"

// SettingHubFrom is the first Moscow day a reports day accrues from the report handed in in Hub (hub_shift_reports)
// when the person has one for the day, else from the post as before; empty or absent — the posts only. It lives inside
// the reports: only with payroll_reports_from on, never before it (v_report_pages.basis, accrue_micros).
const SettingHubFrom = "payroll_basis_hub_from"

// SourceReports is a day accrued from the shift reports (report_accruals).
const SourceReports = "reports"

// Reasons of the reports' days in «не занесено».
const (
	// reasonReportPending opens the reason of a day the reports did not accrue (held: kept as posted).
	reasonReportPending = "по отчёту не начислено"
	// reasonShiftNoReport opens the reason of a worked shift without a posted report.
	reasonShiftNoReport = "смена без отчёта"
	// reasonBoardWaits is why a day of the board «Отчёт» without a counted Hub report is not accrued.
	reasonBoardWaits = "сдаёт смену доской: учтённого отчёта хаба за день нет — пост и таблица его не заменяют, день ждёт «Подтверждаю» на доске"
)

// afterPlan is what a source after the sheets says about every tab's day from its switch day on.
type afterPlan interface {
	source() string
	start() string
	// wanted are the days the source accrues, by "<model>/<name>:<date>".
	wanted() map[string]factDay
	// holds says the source cannot answer for the day: it keeps what is posted.
	holds(model, name, date string) bool
	// marks are the rows of «не занесено» the source adds: the days it did not accrue, unknown.
	marks() []unenteredRow
	// lost is what the source has that no tab takes.
	lost() []Unaccrued
}

// ReportsFrom is the switch day to the reports, "" when they do not accrue.
func ReportsFrom(ctx context.Context, q ledger.Querier) (string, error) {
	return settingDay(ctx, q, SettingReportsFrom)
}

// SetReportsFrom sets the switch day to the reports ("" turns them off). It must not precede the accrual date, and the
// facts must be off: only one source after the sheets.
func SetReportsFrom(ctx context.Context, q ledger.Querier, day string, now time.Time) error {
	if day != "" {
		t, err := time.Parse(ts.DateLayout, day)
		if err != nil || t.Format(ts.DateLayout) != day {
			return fmt.Errorf("дата переключения: нужна ГГГГ-ММ-ДД, а не %q", day)
		}
		from, err := AccrualFrom(ctx, q)
		if err != nil {
			return err
		}
		if day < from {
			return fmt.Errorf("дата переключения %s раньше accrual_from %s", day, from)
		}
		other, err := FactsFrom(ctx, q)
		if err != nil {
			return err
		}
		if other != "" {
			return fmt.Errorf("уже включены начисления из фактов хаба с %s: два источника после таблиц сразу нельзя — сначала ledger payroll facts-from --off", other)
		}
	}
	hubFrom, err := HubFrom(ctx, q)
	if err != nil {
		return err
	}
	if hubFrom != "" && (day == "" || day > hubFrom) {
		return fmt.Errorf("отчёты хаба как основа дня включены с %s (%s): отчёты смен без них не выключить и не начать позже — сначала ledger payroll hub-from --off",
			hubFrom, SettingHubFrom)
	}
	_, err = q.ExecContext(ctx, `INSERT INTO settings(key, value, note, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		SettingReportsFrom, day, reportsFromNote, ts.Format(now))
	return err
}

// HubFrom is the first day a reports day accrues from Hub's handed-in report, "" when the posts only.
func HubFrom(ctx context.Context, q ledger.Querier) (string, error) {
	return settingDay(ctx, q, SettingHubFrom)
}

// SetHubFrom sets the first day a reports day accrues from Hub's handed-in report ("" turns it off). The reports must
// accrue (payroll_reports_from) from that day already: Hub's report is a basis of the reports' days, not a source of
// its own.
func SetHubFrom(ctx context.Context, q ledger.Querier, day string, now time.Time) error {
	if day != "" {
		t, err := time.Parse(ts.DateLayout, day)
		if err != nil || t.Format(ts.DateLayout) != day {
			return fmt.Errorf("дата: нужна ГГГГ-ММ-ДД, а не %q", day)
		}
		reports, err := ReportsFrom(ctx, q)
		if err != nil {
			return err
		}
		if reports == "" {
			return fmt.Errorf("отчёты смен не начисляют (%s пуст): отчёт хаба — основа дня отчётов, сначала ledger payroll reports-from", SettingReportsFrom)
		}
		if day < reports {
			return fmt.Errorf("дата %s раньше начала отчётов смен %s (%s)", day, reports, SettingReportsFrom)
		}
	}
	_, err := q.ExecContext(ctx, `INSERT INTO settings(key, value, note, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		SettingHubFrom, day, hubFromNote, ts.Format(now))
	return err
}

const hubFromNote = "С какого дня (МСК) день человека начисляется по отчёту, сданному в хабе (hub_shift_reports), когда он есть за человека и день, " +
	"иначе по посту, как прежде; пусто — хаб в начисления не входит. Только вместе с payroll_reports_from и не раньше неё. " +
	"Ставит и снимает ledger payroll hub-from; откат — --off и пересборка"

const reportsFromNote = "С какого дня (МСК) начисления людям — из отчётов смен (report_accruals), а не из таблиц выплат; пусто — только таблицы. " +
	"Ставит и снимает ledger payroll reports-from; откат — --off и пересборка. Вместе с payroll_facts_from не ставится"

// AfterFrom is the switch day of whichever source after the sheets is on and its name; "", "" — the sheets only.
func AfterFrom(ctx context.Context, q ledger.Querier) (day, source string, err error) {
	facts, err := FactsFrom(ctx, q)
	if err != nil {
		return "", "", err
	}
	reports, err := ReportsFrom(ctx, q)
	if err != nil {
		return "", "", err
	}
	// The third case: Hub's handed-in report is a basis of the reports' days, never on without them or before them.
	hubFrom, err := HubFrom(ctx, q)
	if err != nil {
		return "", "", err
	}
	switch {
	case facts != "" && reports != "":
		return "", "", fmt.Errorf("включены оба источника после таблиц: %s с %s и %s с %s — оставьте один (ledger payroll facts-from --off или reports-from --off)",
			SettingFactsFrom, facts, SettingReportsFrom, reports)
	case hubFrom != "" && (reports == "" || hubFrom < reports):
		return "", "", fmt.Errorf("отчёты хаба как основа дня (%s) с %s, а отчёты смен (%s) — «%s»: хаб — только внутри отчётов и не раньше них (ledger payroll hub-from --off)",
			SettingHubFrom, hubFrom, SettingReportsFrom, reports)
	case facts != "":
		return facts, SourceFacts, nil
	case reports != "":
		return reports, SourceReports, nil
	}
	return "", "", nil
}

// planAfter reads the source after the sheets that is on; nil — the sheets accrue everything.
func planAfter(ctx context.Context, q ledger.Querier, now time.Time) (afterPlan, error) {
	from, source, err := AfterFrom(ctx, q)
	if err != nil {
		return nil, err
	}
	switch source {
	case SourceFacts:
		return planFacts(ctx, q, from, now)
	case SourceReports:
		return planReports(ctx, q, from, now)
	}
	return nil, nil
}

// sourceName says a source after the sheets in Russian.
func sourceName(source string) string {
	if source == SourceReports {
		return "отчёты смен"
	}
	return "факты хаба"
}

// ---- the reports ----

// reportBasis is what a reports day was counted from: the posted revenue and the terms.
type reportBasis struct {
	hubReports, saleRefs, hubPots, pages string
	net, fix                             money.Micros
	rate                                 *float64
}

// reportPlan is what the shift reports say about every tab's day from the switch on.
type reportPlan struct {
	potHeldTabs map[string]bool
	potFrom     string
	from        string
	want        map[string]factDay
	held        map[string]string // "<model>/<name>:<date>" → why the reports cannot answer for it
	// waiting are the days of the board «Отчёт» with no counted Hub report: nothing accrues (not held as posted), each
	// stands in «не занесено» as unknown with why.
	waiting   map[string]string
	markers   []unenteredRow
	unaccrued []Unaccrued
	// paid holds the exact amount cleared on each protected day, by "<model>/<name>:<date>" (loadGuard).
	paid map[string]money.Micros
	open map[string]PendingChange // the open pending changes by day
}

func (p *reportPlan) source() string             { return SourceReports }
func (p *reportPlan) start() string              { return p.from }
func (p *reportPlan) wanted() map[string]factDay { return p.want }
func (p *reportPlan) marks() []unenteredRow      { return p.markers }
func (p *reportPlan) lost() []Unaccrued          { return p.unaccrued }
func (p *reportPlan) holds(model, name, date string) bool {
	_, ok := p.held[model+"/"+name+":"+date]
	return ok || (date >= p.potFrom && p.potHeldTabs[model+"/"+name])
}

// blockingFlags are the flags of a post that keep it out of the pay base (as v_report_pages and reports.Blocking).
var blockingFlags = map[string]string{
	"unknown_author": "автор не узнан",
	"no_date":        "дату не прочитать",
	"parse_error":    "правка сообщения не разобрана как отчёт",
	"sum_mismatch":   "строки не сходятся с «Общим доходом»",
	"date_mismatch":  "дата дальше суток от дня отправки",
}

// planReports reads report_accruals from the switch day on, keyed to each person's tab of the model, and what holds a
// day: a post of the day blocked by a flag or with a page not mapped to Hub, no rate to price it, or money of the day
// (in the sheet or posted) with no posted report.
func planReports(ctx context.Context, q ledger.Querier, from string, now time.Time) (*reportPlan, error) {
	p := &reportPlan{from: from, want: map[string]factDay{}, held: map[string]string{}, waiting: map[string]string{}}
	potStatus, err := hub.ReadPotStatus(ctx, q)
	if err != nil {
		return nil, err
	}
	p.potFrom = potStatus.From
	potHolds, err := hub.PotTabHolds(ctx, q, potStatus, "", now)
	if err != nil {
		return nil, err
	}
	tabs, tabOf, err := planTabs(ctx, q)
	if err != nil {
		return nil, err
	}
	p.potHeldTabs = map[string]bool{}
	for _, t := range tabs {
		if len(potHolds[hub.PotTab{Person: t.person, Model: ledger.Slug(t.model)}]) > 0 {
			p.potHeldTabs[t.model+"/"+t.name] = true
		}
	}
	hold := func(key, why string) {
		if _, ok := p.held[key]; !ok {
			p.held[key] = why
		}
	}
	refsByDay, err := reportSaleRefs(ctx, q, from)
	if err != nil {
		return nil, err
	}
	// reported are the days report_accruals has a row for; potOnly those of them whose row holds only pot shares (no
	// page of a shift): a share is revenue beside the day's report, not its report, so it does not release what waits
	// for or holds a day without one.
	reported, potOnly := map[string]bool{}, map[string]bool{}
	rows, err := q.QueryContext(ctx, `SELECT person, model, day, pages, net_micros, rate, fix_micros, amount_micros, COALESCE(reason, ''),coalesce(hub_reports,'[]'),
 coalesce((SELECT json_group_array(json(j.value)) FROM json_each(a.pots) j WHERE j.value->>'distributionId' IS NOT NULL),'[]')
		FROM report_accruals a WHERE day >= ? ORDER BY person, model, day`, from)
	if err != nil {
		return nil, err
	}
	type lostKey struct{ person, model string }
	lost := map[lostKey]*Unaccrued{}
	for rows.Next() {
		var person, model, day, pages, reason, hubReports, hubPots string
		var net, fix int64
		var rate sql.NullFloat64
		var amount sql.NullInt64
		if err := rows.Scan(&person, &model, &day, &pages, &net, &rate, &fix, &amount, &reason, &hubReports, &hubPots); err != nil {
			rows.Close()
			return nil, err
		}
		t, ok := tabOf[person+"\x00"+ledger.Slug(model)]
		if model == "" || !ok {
			k := lostKey{person, model}
			u := lost[k]
			if u == nil {
				u = &Unaccrued{Person: person, Model: model, Reason: reason}
				if u.Reason == "" {
					u.Reason = "нет вкладки человека в таблице выплат модели «" + model + "»"
				}
				lost[k] = u
			}
			u.NetMicros += net
			u.Days++
			continue
		}
		key := t.model + "/" + t.name + ":" + day
		if reported[key] {
			rows.Close()
			return nil, fmt.Errorf("несколько начислений по отчётам для %s", key)
		}
		reported[key] = true
		potOnly[key] = pages == "[]"
		if !amount.Valid {
			hold(key, fmt.Sprintf("нет ставки: %s — выручка по отчёту %s", reason, money.Micros(net).Cents()))
			continue
		}
		saleRefs := refsByDay[[3]string{person, ledger.Slug(model), day}]
		if saleRefs == "" {
			saleRefs = "[]"
		}
		b := &reportBasis{pages: pages, hubReports: hubReports, hubPots: hubPots, saleRefs: saleRefs, net: money.Micros(net), fix: money.Micros(fix)}
		if rate.Valid {
			v := rate.Float64
			b.rate = &v
		}
		p.want[key] = factDay{model: t.model, name: t.name, person: t.person, date: day, amount: money.Micros(amount.Int64), basis: b}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, u := range lost {
		p.unaccrued = append(p.unaccrued, *u)
	}
	sort.Slice(p.unaccrued, func(i, j int) bool {
		a, b := p.unaccrued[i], p.unaccrued[j]
		if a.Person != b.Person {
			return a.Person < b.Person
		}
		return a.Model < b.Model
	})

	// A day that accrues from Hub's handed-in report (v_report_pages.basis hub) does not hang on its post.
	hubDays := map[string]bool{}
	rows, err = q.QueryContext(ctx, `SELECT DISTINCT person, report_date FROM v_report_pages WHERE basis = 'hub' AND report_date >= ?`, from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var person, date string
		if err := rows.Scan(&person, &date); err != nil {
			rows.Close()
			return nil, err
		}
		hubDays[person+"\x00"+date] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// A version Hub served for a person's day that could not be stored holds every tab of the person that day: the day
	// is neither Hub's whole nor the post's by default.
	hubFrom, err := HubFrom(ctx, q)
	if err != nil {
		return nil, err
	}
	if hubFrom != "" {
		rows, err = q.QueryContext(ctx, `SELECT id, person, report_date, problem FROM hub_shift_reports
			WHERE current = 1 AND problem IS NOT NULL AND person IS NOT NULL AND report_date >= ? AND report_date >= ? ORDER BY id`, from, hubFrom)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var person, date, problem string
			if err := rows.Scan(&id, &person, &date, &problem); err != nil {
				rows.Close()
				return nil, err
			}
			for _, t := range tabOf {
				if t.person == person {
					hold(t.model+"/"+t.name+":"+date, fmt.Sprintf("отчёт хаба не сохранён: версия %d — %s (ledger health)", id, problem))
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// From Hub's report day on, a day of a person on the board «Отчёт» (v_board_spans) answers only to their counted Hub
	// report: the post and the sheet neither accrue it nor hold it as posted, and without the report it waits. A day whose
	// Hub report moved to another date with the shift's newer version (a night shift) answers to nothing: its report is
	// the other day's, so it is released — not held, not waiting.
	var spans []BoardSpan
	moved := map[string]bool{}
	if hubFrom != "" {
		if spans, err = BoardSpans(ctx, q); err != nil {
			return nil, err
		}
		rows, err = q.QueryContext(ctx, `SELECT DISTINCT o.person, o.report_date FROM hub_shift_reports o
			JOIN hub_shift_reports c ON c.shift_id = o.shift_id AND c.current = 1 AND c.report_date <> o.report_date
			WHERE o.current = 0 AND o.person IS NOT NULL AND o.report_date >= ? AND o.report_date >= ?
			  AND NOT EXISTS (SELECT 1 FROM hub_shift_reports x WHERE x.person = o.person AND x.report_date = o.report_date AND x.current = 1)`,
			from, hubFrom)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var person, date string
			if err := rows.Scan(&person, &date); err != nil {
				rows.Close()
				return nil, err
			}
			moved[person+"\x00"+date] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// hubOnly says the person's day answers only to Hub's report; it adds the day to the waiting ones unless it moved.
	hubOnly := func(key, person, date string) bool {
		if hubFrom == "" || date < hubFrom {
			return false
		}
		if moved[person+"\x00"+date] {
			return true
		}
		if !onBoard(spans, person, date) {
			return false
		}
		if _, ok := p.held[key]; !ok {
			p.waiting[key] = reasonBoardWaits
		}
		return true
	}
	// The board's days with a post (or a draft) and no Hub report; a pot share of the day does not stand in for it.
	rows, err = q.QueryContext(ctx, `SELECT DISTINCT person, report_date, model FROM v_report_pages
		WHERE board = 1 AND basis = 'hub' AND hub_state IS NULL AND report_date >= ?`, from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var person, date, model string
		if err := rows.Scan(&person, &date, &model); err != nil {
			rows.Close()
			return nil, err
		}
		if t, ok := tabOf[person+"\x00"+ledger.Slug(model)]; ok && model != "" {
			if key := t.model + "/" + t.name + ":" + date; !reported[key] || potOnly[key] {
				hubOnly(key, person, date)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// The current posts of the days that cannot be read whole: blocked by a flag, or with a page in shift not mapped.
	models, err := HubPageModels(ctx, q)
	if err != nil {
		return nil, err
	}
	rows, err = q.QueryContext(ctx, `SELECT p.id, p.person, p.report_date, p.model, p.flags,
		COALESCE((SELECT json_group_array(json_array(COALESCE(pp.page_label, ''), pp.name, pp.in_shift)) FROM shift_report_post_pages pp
		  WHERE pp.post_id = p.id), '[]')
		FROM shift_report_posts p WHERE p.current = 1 AND p.person IS NOT NULL AND p.report_date >= ? ORDER BY p.id`, from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var person, date, topicModel, flagsText, pagesText string
		if err := rows.Scan(&id, &person, &date, &topicModel, &flagsText, &pagesText); err != nil {
			rows.Close()
			return nil, err
		}
		if hubDays[person+"\x00"+date] || (hubFrom != "" && date >= hubFrom && onBoard(spans, person, date)) {
			continue
		}
		var flags []string
		_ = json.Unmarshal([]byte(flagsText), &flags)
		var pages [][]any
		_ = json.Unmarshal([]byte(pagesText), &pages)
		var blocked []string
		for _, f := range flags {
			if text, ok := blockingFlags[f]; ok {
				blocked = append(blocked, text)
			}
		}
		pageModels := map[string]bool{}
		var unmapped []string
		for _, pg := range pages {
			if len(pg) != 3 {
				continue
			}
			label, _ := pg[0].(string)
			name, _ := pg[1].(string)
			in, _ := pg[2].(float64)
			m := topicModel
			if label != "" {
				if hm, ok := models[label]; ok {
					m = hm
				}
			} else if in == 1 {
				unmapped = append(unmapped, "«"+name+"»")
			}
			if m != "" {
				pageModels[m] = true
			}
		}
		if len(pageModels) == 0 && topicModel != "" {
			pageModels[topicModel] = true
		}
		var why string
		switch {
		case len(blocked) > 0:
			why = fmt.Sprintf("отчёт не разобран: пост %d — %s (ledger report posts --flagged)", id, strings.Join(blocked, "; "))
		case len(unmapped) > 0:
			why = fmt.Sprintf("отчёт не разобран: в посте %d страница %s не сопоставлена со страницей хаба (pages топика в report_topics)", id,
				strings.Join(unmapped, ", "))
		default:
			continue
		}
		for m := range pageModels {
			if t, ok := tabOf[person+"\x00"+ledger.Slug(m)]; ok {
				hold(t.model+"/"+t.name+":"+date, why)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Compare page identities across versions of the same message. A blocked edit cannot
	// release the day previously held by the latest unblocked version, without re-holding
	// older historical dates that an earlier valid edit already moved away from.
	retracted := map[string]bool{}
	rows, err = q.QueryContext(ctx, `SELECT DISTINCT o.person,o.report_date,o.model,op.page_label,
       EXISTS(SELECT 1 FROM json_each(c.flags) f WHERE f.value IN ('parse_error','unknown_author','no_date','sum_mismatch','date_mismatch')),
       o.id = (SELECT MAX(p2.id) FROM shift_report_posts p2
               WHERE p2.peer=o.peer AND p2.topic=o.topic AND p2.msg_id=o.msg_id AND p2.current=0
                 AND NOT EXISTS (SELECT 1 FROM json_each(p2.flags) f WHERE f.value IN ('parse_error','unknown_author','no_date','sum_mismatch','date_mismatch')))
       FROM shift_report_posts o JOIN shift_report_post_pages op ON op.post_id=o.id AND op.in_shift=1
       LEFT JOIN shift_report_posts c ON c.peer=o.peer AND c.topic=o.topic AND c.msg_id=o.msg_id AND c.current=1
       WHERE o.current=0 AND o.person IS NOT NULL AND o.report_date>=? AND op.page_label IS NOT NULL
         AND NOT EXISTS (SELECT 1 FROM json_each(o.flags) f WHERE f.value IN ('parse_error','unknown_author','no_date','sum_mismatch','date_mismatch'))
         AND NOT EXISTS (SELECT 1 FROM shift_report_post_pages cp
           WHERE cp.post_id=c.id AND cp.in_shift=1 AND cp.page_label=op.page_label
             AND c.person=o.person AND c.report_date=o.report_date AND c.model=o.model COLLATE NOCASE)`, from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var person, date, model, label string
		var blocked, latestPrior bool
		if err := rows.Scan(&person, &date, &model, &label, &blocked, &latestPrior); err != nil {
			rows.Close()
			return nil, err
		}
		if hubDays[person+"\x00"+date] || (hubFrom != "" && date >= hubFrom && onBoard(spans, person, date)) {
			continue
		}
		if mapped := models[label]; mapped != "" {
			model = mapped
		}
		if t, ok := tabOf[person+"\x00"+ledger.Slug(model)]; ok {
			key := t.model + "/" + t.name + ":" + date
			if blocked && latestPrior {
				hold(key, "правка отчёта не разобрана: день ждёт исправления")
			} else {
				retracted[key] = true
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// A pot-only day can disappear when a distribution is reversed or held. Its booked basis identifies
	// that withdrawal even when the current mirror no longer contains a payable line.
	rows, err = q.QueryContext(ctx, `SELECT tab||':'||day, coalesce(json_array_length(pages)=0,0)
        FROM v_booked_report_days WHERE day>=? AND hub_pots<>'[]'`, from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var key string
		var potOnly bool
		if err := rows.Scan(&key, &potOnly); err != nil {
			rows.Close()
			return nil, err
		}
		if potOnly {
			retracted[key] = true
		} else if w, ok := p.want[key]; ok && w.basis.pages == "[]" {
			// An extant pot does not replace a missing shift report.
			delete(reported, key)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Money of a day with no posted report: in the sheet, or posted already. A day that answers only to Hub's report or
	// whose post was retracted is not held by them. A pot share alone is no report: a sheet day keeps its money, and a
	// posted day too unless what is posted is itself a share alone (else every share-only day would hold itself).
	rows, err = q.QueryContext(ctx, `SELECT model, name, person, date FROM payroll_days WHERE person IS NOT NULL AND amount <> 0 AND date >= ?`, from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var model, name, person, date string
		if err := rows.Scan(&model, &name, &person, &date); err != nil {
			rows.Close()
			return nil, err
		}
		if key := model + "/" + name + ":" + date; (!reported[key] || potOnly[key]) && !hubOnly(key, person, date) && !retracted[key] {
			hold(key, "отчёта нет: в таблице день есть, опубликованного отчёта за него нет")
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	posted, err := postedDays(ctx, q, from)
	if err != nil {
		return nil, err
	}
	// The days posted from the reports with a shift's pages (a snapshot of none — the pages were not recorded yet — is
	// not taken for one).
	shiftBooked := map[string]bool{}
	rows, err = q.QueryContext(ctx, `SELECT tab||':'||day FROM v_booked_report_days WHERE day>=? AND pages<>'[]'`, from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return nil, err
		}
		shiftBooked[key] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	personOf := map[string]string{}
	for _, t := range tabs {
		personOf[t.model+"/"+t.name] = t.person
	}
	for key, source := range posted {
		if reported[key] && !(potOnly[key] && (source != SourceReports || shiftBooked[key])) {
			continue
		}
		if model, name, date, ok := splitDayKey(key); ok && hubOnly(key, personOf[model+"/"+name], date) {
			continue
		}
		if retracted[key] {
			continue
		}
		hold(key, "отчёта нет: день проведён, опубликованного отчёта за него нет")
	}
	for key := range p.waiting {
		if _, ok := p.held[key]; ok {
			delete(p.waiting, key)
		}
	}
	return p, p.mark(ctx, q, tabs, now)
}

// Snapshot only sales on this model's pages. A version may cover several models.
func reportSaleRefs(ctx context.Context, q ledger.Querier, from string) (map[[3]string]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT l.person,p.model,l.report_date,l.transaction_ref
 FROM v_report_lines l JOIN v_report_pages p
 ON p.person=l.person AND p.report_date=l.report_date AND p.page=l.page_label AND p.accrue_micros IS NOT NULL
 WHERE l.counted=1 AND l.report_date>=? AND ((l.source='hub' AND p.basis='hub') OR (l.source='agent' AND p.basis='post' AND p.report_id=l.report_id))
 ORDER BY l.transaction_ref`, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grouped := map[[3]string][]string{}
	for rows.Next() {
		var k [3]string
		var ref string
		if err := rows.Scan(&k[0], &k[1], &k[2], &ref); err != nil {
			return nil, err
		}
		k[1] = ledger.Slug(k[1])
		list := grouped[k]
		if len(list) == 0 || list[len(list)-1] != ref {
			grouped[k] = append(list, ref)
		}
	}
	out := map[[3]string]string{}
	for k, list := range grouped {
		raw, err := json.Marshal(list)
		if err != nil {
			return nil, err
		}
		out[k] = string(raw)
	}
	return out, rows.Err()
}

// mark lists the held days of the last 45 days and the worked shifts without a posted report for «не занесено».
func (p *reportPlan) mark(ctx context.Context, q ledger.Querier, tabs []planTab, now time.Time) error {
	nowMSK := now.In(ts.MSK)
	today := time.Date(nowMSK.Year(), nowMSK.Month(), nowMSK.Day(), 0, 0, 0, 0, ts.MSK)
	first := max(p.from, ts.Date(today.AddDate(0, 0, -unenteredDays)))
	last := ts.Date(today)
	if first > last {
		return nil
	}
	personOf := map[string]string{}
	for _, t := range tabs {
		personOf[t.model+"/"+t.name] = t.person
	}
	why := map[string]string{}
	for k, w := range p.waiting {
		why[k] = w
	}
	for k, w := range p.held {
		why[k] = w
	}
	keys := make([]string, 0, len(why))
	for k := range why {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		model, name, date, ok := splitDayKey(k)
		if !ok || date < first || date > last {
			continue
		}
		p.markers = append(p.markers, unenteredRow{model: model, name: name, person: personOf[model+"/"+name], date: date, page: "—",
			status: "unknown", reason: reasonReportPending + ": " + why[k]})
	}
	gaps, err := ShiftsWithoutReport(ctx, q, first, last, now)
	if err != nil {
		return err
	}
	_, tabOf, err := planTabs(ctx, q)
	if err != nil {
		return err
	}
	for _, g := range gaps {
		t, ok := tabOf[g.Person+"\x00"+ledger.Slug(g.Model)]
		if !ok {
			continue
		}
		p.markers = append(p.markers, unenteredRow{model: t.model, name: t.name, person: t.person, date: g.ReportDate, page: "—",
			from: g.StartedAt, to: g.EndedAt, status: "unknown",
			reason: fmt.Sprintf("%s: смена %s — %s (хаб, %s), опубликованного отчёта за %s нет", reasonShiftNoReport,
				g.StartedAt.In(ts.MSK).Format("02.01 15:04"), g.EndedAt.In(ts.MSK).Format("02.01 15:04"), g.Username, ddmm(g.ReportDate))})
	}
	return nil
}

// ---- the report date of a shift ----

// ReportDate is the report date of a shift: the Moscow date of its start, except that a shift starting within two
// hours before midnight that mostly lies in the next day belongs to the next day — the team dates such a report by the
// day it mostly worked. The same rule links a report to a shift everywhere.
func ReportDate(start, end time.Time) string {
	s := start.In(ts.MSK)
	midnight := time.Date(s.Year(), s.Month(), s.Day()+1, 0, 0, 0, 0, ts.MSK)
	before := midnight.Sub(s)
	if before <= 2*time.Hour && end.After(midnight) && end.Sub(midnight) > before {
		return ts.Date(midnight)
	}
	return ts.Date(s)
}

// ShiftGap is a worked shift of Hub's team facts with no posted report for its person on its report date.
type ShiftGap struct {
	Person     string    `json:"person"`
	Model      string    `json:"model"`
	ReportDate string    `json:"reportDate"`
	UserID     int64     `json:"userId"`
	Username   string    `json:"username"`
	Ref        string    `json:"ref"`
	StartedAt  time.Time `json:"startedAt"`
	EndedAt    time.Time `json:"endedAt"`
	Pages      []string  `json:"pages"`
}

// ShiftsWithoutReport lists the shifts of ledger's mirror of Hub's team facts (hub_works, kind shift) whose report date
// is in [from, to], that ended more than 24 hours before now and whose person resolves, with no report page that accrues
// (v_report_pages.accrue_micros: the post, or Hub's handed-in report from payroll_basis_hub_from) of that person on that
// date. One row per shift and model of its pages. A shift that lies inside an earlier-started shift of the same user is a
// piece of that shift, not a shift of its own: the team facts can carry a night shift's part after midnight under its own
// ref (started at 00:00, ended with the whole shift), and its report is the whole shift's, dated by ReportDate.
func ShiftsWithoutReport(ctx context.Context, q ledger.Querier, from, to string, now time.Time) ([]ShiftGap, error) {
	res, err := NewResolver(ctx, q)
	if err != nil {
		return nil, err
	}
	models, err := HubPageModels(ctx, q)
	if err != nil {
		return nil, err
	}
	// A work is in every window its days touch: the version that ended last stands.
	rows, err := q.QueryContext(ctx, `SELECT ref, payload FROM hub_works WHERE kind = ? AND substr(started_at, 1, 10) BETWEEN ? AND ?
		ORDER BY ref, ended_at`, "shift", addDays(from, -1), to)
	if err != nil {
		return nil, err
	}
	works := map[string]hub.TeamWork{}
	var refs []string
	for rows.Next() {
		var ref, payload string
		if err := rows.Scan(&ref, &payload); err != nil {
			rows.Close()
			return nil, err
		}
		w, err := hub.DecodeTeamWork([]byte(payload))
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("hub_works %s: %w", ref, err)
		}
		if _, seen := works[ref]; !seen {
			refs = append(refs, ref)
		}
		works[ref] = w
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	reported := map[string]bool{}
	rows, err = q.QueryContext(ctx, `SELECT DISTINCT person, report_date FROM v_report_pages WHERE accrue_micros IS NOT NULL
		AND report_date BETWEEN ? AND ?`, from, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var person, date string
		if err := rows.Scan(&person, &date); err != nil {
			rows.Close()
			return nil, err
		}
		reported[person+"\x00"+date] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []ShiftGap
	seen := map[string]bool{}
	for _, ref := range refs {
		w := works[ref]
		if w.Ongoing || now.Sub(w.EndedAt) < 24*time.Hour || pieceOfAnother(w, ref, works) {
			continue
		}
		date := ReportDate(w.StartedAt, w.EndedAt)
		if date < from || date > to {
			continue
		}
		byModel := map[string][]string{}
		var order []string
		for _, pg := range w.Pages {
			m, ok := models[pg.PageLabel]
			if !ok {
				continue
			}
			if _, ok := byModel[m]; !ok {
				order = append(order, m)
			}
			byModel[m] = append(byModel[m], pg.PageLabel)
		}
		for _, m := range order {
			person, err := res.HubPerson(m, w.UserID, w.Username)
			if err != nil || reported[person+"\x00"+date] {
				continue
			}
			k := ref + "\x00" + ledger.Slug(m)
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, ShiftGap{Person: person, Model: m, ReportDate: date, UserID: w.UserID, Username: w.Username, Ref: ref,
				StartedAt: w.StartedAt, EndedAt: w.EndedAt, Pages: byModel[m]})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.ReportDate != b.ReportDate {
			return a.ReportDate < b.ReportDate
		}
		if a.Person != b.Person {
			return a.Person < b.Person
		}
		return a.StartedAt.Before(b.StartedAt)
	})
	return out, nil
}

// pieceOfAnother: another shift of the same user started earlier and ended no earlier than w. One person cannot work two
// shifts at once, so such a w is a piece of the other one.
func pieceOfAnother(w hub.TeamWork, ref string, works map[string]hub.TeamWork) bool {
	for r, o := range works {
		if r != ref && o.UserID == w.UserID && o.StartedAt.Before(w.StartedAt) && !o.EndedAt.Before(w.EndedAt) {
			return true
		}
	}
	return false
}
