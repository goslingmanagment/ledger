package payroll

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/goslingmanagment/ledger/internal/hub"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/goslingmanagment/ledger/internal/auth"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
	"github.com/goslingmanagment/ledger/internal/server"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// GET /v1/payouts/prepare is step 1 of a payout to one person (release 2, L5; the owner's chatter-payout
// skill): what the agency owes now, for which days, which week blocks that closes, what to look at before
// paying, and the text to the person. It writes nothing, sends nothing and moves no money: the owner pays,
// and the journal row of the transfer closes the debt like any payout.

// ErrNoPayoutPerson: the code names nobody with a payout tab.
var ErrNoPayoutPerson = errors.New("человека с таким кодом и вкладкой выплат нет")

// TransferPlaceholder stands in the message for the amount actually sent, which only the transfer knows:
// the owner puts it in before the message goes.
const TransferPlaceholder = "{перевод}"

func init() {
	server.Register(func(s *server.Server) {
		s.Mux.Handle("GET /v1/payouts/prepare", auth.RequireAny(s, []string{auth.ScopePayouts, auth.ScopeRead}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			slug := r.URL.Query().Get("person")
			if !slugRe.MatchString(slug) {
				server.WriteError(w, http.StatusBadRequest, fmt.Sprintf("person: нужен код человека (slug), а не %q", slug))
				return
			}
			brief, err := PreparePayout(r.Context(), s.Store.RO, slug, ts.Now())
			if errors.Is(err, ErrNoPayoutPerson) {
				server.WriteError(w, http.StatusNotFound, err.Error())
				return
			}
			if err != nil {
				s.Log.Error("payout prepare", "key", auth.KeyName(r.Context()), "err", err)
				server.WriteError(w, http.StatusInternalServerError, "выплата не подготовлена: сбой сервиса, подробности в журнале")
				return
			}
			server.WriteJSON(w, http.StatusOK, brief)
		})))
	})
}

// Kinds of a brief's line.
const (
	LineWeek      = "week"      // the fully unpaid days of a week block: cells, base, rate, pay
	LineRemainder = "remainder" // the unpaid part of a day an earlier payout paid partly
	LineDay       = "day"       // an unpaid day whose cells the tab no longer has
	LineOpening   = "opening"   // the frozen debt from before accrualFrom
	LineOther     = "other"     // a manual posting on the debt
	LineUnsplit   = "unsplit"   // the part of the debt the days do not explain (payable_days behind the books)
	// LineRounding pays nothing: it shows what the lines' own cents leave of the total in cents, so the shown
	// lines add up to it. It is no day, no week block and no part of the FIFO.
	LineRounding  = "rounding"
	LineDeduction = "deduction" // open chargeback deduction (negative)
	LineRestore   = "restore"   // open restore of a previously settled deduction (positive)
)

// PrepareDay is one unpaid day of a line.
type PrepareDay struct {
	Date        string       `json:"date"`
	Pages       []PayoutPage `json:"pages"`
	ValueMicros int64        `json:"valueMicros"` // the day's cells summed: the number the line shows
	PayMicros   int64        `json:"payMicros"`   // unpaid of the day
	// Source is "facts" for a day accrued from Hub's facts (from settings.payroll_facts_from): the pages are Hub's, the
	// value is the net of the person's shares; "reports" for a day accrued from the shift reports (from
	// settings.payroll_reports_from): the pages are the posted ones. Empty — the sheet's.
	Source string `json:"source,omitempty"`
	// Pots are the person's pot shares of a reports day (R3): in the value beside the pages, paid at the tab's rate.
	Pots []PayoutPot `json:"pots,omitempty"`
}

// PrepareLine is one line of the brief and of the message. The lines' pays add up to amountMicros.
type PrepareLine struct {
	Kind       string       `json:"kind"`
	Model      string       `json:"model,omitempty"`
	Tab        string       `json:"tab,omitempty"`
	Source     string       `json:"source,omitempty"` // of a tab's days: "facts" — Hub's net of the person's shares, "reports" — the posted amounts; empty — the sheet's
	Week       string       `json:"week,omitempty"`   // the first day of the block
	From       string       `json:"from"`
	To         string       `json:"to"`
	Days       []PrepareDay `json:"days,omitempty"`
	BaseMicros *int64       `json:"baseMicros,omitempty"` // week: the cells summed
	Rate       *float64     `json:"rate,omitempty"`       // week: «Ставка %» of the tab, or Hub's term from payroll_terms_hub_from
	// ExtraMicros is what the shown pay of a week line stands above base × rate: the shift fixes of worked days,
	// or the sheet's own rounding.
	ExtraMicros int64 `json:"extraMicros,omitempty"`
	PayMicros   int64 `json:"payMicros"`
	// ShownMicros is the line's own pay rounded to whole cents, as the message prints it. Where these cents miss the
	// total in cents, the rounding line at the end shows the difference: the shown lines add up to the shown total.
	ShownMicros int64  `json:"shownMicros"`
	Text        string `json:"text"`
}

// PrepareBlock is a week block the payout pays to the end: the owner marks it paid in the tab.
type PrepareBlock struct {
	Model string `json:"model"`
	Tab   string `json:"tab"`
	Week  string `json:"week"`
	From  string `json:"from"` // the block's days in this payout
	To    string `json:"to"`
	// WeekOver is false while days may still come into the block. The tab's mark is «да» all the same: the tab's header
	// counts only «да» and «нет», and any other word breaks the tab (paid + to pay no longer equal the blocks). A day that
	// comes into a paid week stays the books' debt, accrued from its source and in the next payout; the mirror never
	// writes into a paid week.
	WeekOver bool `json:"weekOver"`
}

// PrepareFlag is something to look at before paying. It never goes into the message.
type PrepareFlag struct {
	Kind    string `json:"kind"`
	Blocker bool   `json:"blocker"`
	Text    string `json:"text"`
}

// PreparePeriod is the oldest unpaid day (FIFO, the opening's date included) through the last accrued one.
type PreparePeriod struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// PrepareSuggestion is the amount rounded the way the owner usually pays: a hint, never in the message.
type PrepareSuggestion struct {
	TransferMicros int64 `json:"transferMicros"`
	// AboveTableMicros is the rounding up: a journal row of its own, «сверх таблицы».
	AboveTableMicros int64  `json:"aboveTableMicros"`
	Note             string `json:"note"`
}

// PrepareChargebacks carries Hub snapshot freshness metadata for Workboard sync locking.
type PrepareChargebacks struct {
	Rev int64 `json:"rev"`
}

// PayoutBrief is the reply of GET /v1/payouts/prepare.
type PayoutBrief struct {
	OK           bool               `json:"ok"`
	Slug         string             `json:"slug"`
	Name         string             `json:"name"`
	Status       string             `json:"status"`
	GeneratedAt  string             `json:"generatedAt"`
	AccrualFrom  string             `json:"accrualFrom"`
	FactsFrom    string             `json:"factsFrom"`
	ReportsFrom  string             `json:"reportsFrom"`
	AmountMicros int64              `json:"amountMicros"` // v_payables balance now; ≤ 0 — nothing to pay
	Nothing      string             `json:"nothing,omitempty"`
	ToPayMicros  *int64             `json:"toPayMicros"` // «К выплате» of the person's tabs
	Period       *PreparePeriod     `json:"period"`
	Lines        []PrepareLine      `json:"lines"`
	Blocks       []PrepareBlock     `json:"blocks"`
	Flags        []PrepareFlag      `json:"flags"`
	Blockers     int                `json:"blockers"`
	Suggestion   *PrepareSuggestion `json:"suggestion"`
	// Message is the text to the person (the template of the finance skill) with the exact amount; the
	// placeholder stands where the amount sent goes. Empty when there is nothing to pay.
	Message     string              `json:"message"`
	Placeholder string              `json:"placeholder"`
	Checks      PayoutChecks        `json:"checks"`
	Chargebacks *PrepareChargebacks `json:"chargebacks,omitempty"`
	// PendingChanges are the person's paid days whose change waits for the owner (under the reports).
	PendingChanges []PendingOut `json:"pendingChanges"`
}

type prepTab struct {
	model, name, status, errText, fetchedAt string
	rate                                    *float64
	listed                                  bool
	tableStatus, tableErr                   string
	shiftFix                                float64
}

type prepUnpaid struct {
	kind, date, model, name, source string
	amount, paid, unpaid            int64
}

type prepCells struct {
	bookedTerms *dayTerms
	week        string
	pages       []PayoutPage
	pots        []PayoutPot
	value       int64
	hasShift    bool
}

type prepTerms struct {
	slug      string
	tabs      map[string]*prepTab
	termsFrom string
	hub       HubTerms
}

type dayTerms struct {
	rate      *float64
	shareBP   *int64
	fixMicros int64
}

func (dt dayTerms) share(net int64) int64 {
	if dt.shareBP != nil {
		return money.ShareBP(net, *dt.shareBP)
	}
	if dt.rate == nil {
		return 0
	}
	return money.ShareRate(net, *dt.rate)
}

// forDay returns the rate and shift fix that price one day of a tab. For a day accrued after the sheets
// (reports or facts) on or after settings.payroll_terms_hub_from, Hub's people registry term holding on that
// day wins over the tab header; otherwise (before termsFrom, when unset, for sheet days, or when the registry
// has no term for the day) the tab header stands.
func (pt prepTerms) forDay(model, tabName, date, source string) dayTerms {
	if source != "" && pt.termsFrom != "" && date >= pt.termsFrom {
		if h := pt.hub.On(pt.slug, model, date); h != nil {
			r := h.Rate()
			bp := h.ShareBP
			return dayTerms{rate: &r, shareBP: &bp, fixMicros: h.FixMicros}
		}
	}
	if t := pt.tabs[tabKey(model, tabName)]; t != nil {
		return dayTerms{rate: t.rate, fixMicros: int64(money.FromFloat(t.shiftFix))}
	}
	return dayTerms{}
}

func sameDayTerms(a, b dayTerms) bool {
	if a.fixMicros != b.fixMicros {
		return false
	}
	if a.rate == nil || b.rate == nil {
		return a.rate == nil && b.rate == nil
	}
	return math.Abs(*a.rate-*b.rate) < 1e-9
}

func tabKey(model, name string) string { return model + "/" + name }

// PreparePayout reads one person's payout brief in one snapshot. The amount is the debt of the books
// (v_payables); the lines are the unpaid days of payable_days with the cells of payroll_days, so they add
// up to the amount to the micro; when payable_days lags the books, the difference is a line and a blocker.
func PreparePayout(ctx context.Context, db *sql.DB, slug string, now time.Time) (PayoutBrief, error) {
	b := PayoutBrief{OK: true, Slug: slug, GeneratedAt: ts.Format(now), Lines: []PrepareLine{}, Blocks: []PrepareBlock{},
		Flags: []PrepareFlag{}, Placeholder: TransferPlaceholder, PendingChanges: []PendingOut{}}
	tx, err := db.BeginTx(ctx, nil) // on the read pool: one snapshot
	if err != nil {
		return b, err
	}
	defer tx.Rollback()
	if b.AccrualFrom, err = AccrualFrom(ctx, tx); err != nil {
		return b, err
	}
	if b.FactsFrom, err = FactsFrom(ctx, tx); err != nil {
		return b, err
	}
	if b.ReportsFrom, err = ReportsFrom(ctx, tx); err != nil {
		return b, err
	}
	termsFrom, err := TermsHubFrom(ctx, tx)
	if err != nil {
		return b, err
	}
	var hubTerms HubTerms
	if termsFrom != "" {
		if hubTerms, err = LoadHubTerms(ctx, tx); err != nil {
			return b, err
		}
	}
	people, err := payoutPeople(ctx, tx)
	if err != nil {
		return b, err
	}
	var p *PayoutPerson
	for i := range people {
		if people[i].Slug == slug {
			p = &people[i]
		}
	}
	if p == nil {
		return b, fmt.Errorf("%s: %w", slug, ErrNoPayoutPerson)
	}
	b.Name, b.Status, b.AmountMicros, b.ToPayMicros = p.Name, p.Status, p.BalanceMicros, p.ToPayMicros
	if b.Checks, err = payoutChecks(ctx, tx, now); err != nil {
		return b, err
	}
	res, err := NewResolver(ctx, tx)
	if err != nil {
		return b, err
	}
	card, _ := res.BySlug(slug)
	tabs, err := prepareTabs(ctx, tx, slug)
	if err != nil {
		return b, err
	}
	unpaid, err := prepareUnpaid(ctx, tx, slug)
	if err != nil {
		return b, err
	}
	clawbacks, err := prepareClawbacks(ctx, tx, slug)
	if err != nil {
		return b, err
	}
	oldest := "" // nothing owed: every «не занесено» counts
	if len(unpaid) > 0 && (b.AmountMicros > 0 || len(clawbacks) > 0) {
		b.Period = &PreparePeriod{From: unpaid[0].date, To: unpaid[0].date}
		for _, u := range unpaid {
			b.Period.From, b.Period.To = min(b.Period.From, u.date), max(b.Period.To, u.date)
		}
		oldest = b.Period.From
	}
	cells, err := prepareCells(ctx, tx, slug, oldest, unpaid)
	if err != nil {
		return b, err
	}
	memos, err := prepareMemos(ctx, tx, slug)
	if err != nil {
		return b, err
	}

	today := ts.Date(now)
	f := &flagger{b: &b}
	pt := prepTerms{slug: slug, tabs: tabs, termsFrom: termsFrom, hub: hubTerms}
	if b.AmountMicros > 0 {
		b.Lines = prepareLines(unpaid, clawbacks, cells, pt, b.AmountMicros, b.AccrualFrom, memos, f)
		b.Blocks = prepareBlocks(b.Lines, today)
		b.Message = prepareMessage(b.Lines, b.AmountMicros)
		b.Suggestion = suggest(b.AmountMicros)
		unfinished(b.Lines, card, now, f)
	} else {
		if len(clawbacks) > 0 {
			// The debt may hold an advance (payable_days kind advance, unpaid < 0) the day lines leave out: it is its own
			// line, so the lines still add up to the debt and no false «fifo» comes up.
			var adv int64
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(unpaid), 0) FROM payable_days
				WHERE person = ? AND kind = 'advance'`, slug).Scan(&adv); err != nil {
				return b, err
			}
			b.Lines = prepareLines(unpaid, clawbacks, cells, pt, b.AmountMicros-adv, b.AccrualFrom, memos, f)
			if adv != 0 {
				b.Lines = withAdvanceLine(b.Lines, adv, b.AmountMicros)
			}
			switch {
			case b.AmountMicros < 0 && adv != 0:
				b.Nothing = fmt.Sprintf("выплачено вперёд %s, с вычетами чарджбэков минус %s: платить нечего, перенесётся на следующие смены",
					money.Micros(-adv).Cents(), money.Micros(-b.AmountMicros).Cents())
			case b.AmountMicros < 0:
				b.Nothing = fmt.Sprintf("после вычетов чарджбэков минус %s: платить нечего, перенесётся на следующие смены", money.Micros(-b.AmountMicros).Cents())
			case adv != 0:
				b.Nothing = "долга нет (закрыто выплаченным вперёд и вычетами чарджбэков): платить нечего"
			default:
				b.Nothing = "долга нет (закрыто вычетами чарджбэков): платить нечего"
			}
		} else {
			b.Nothing = "долга нет: платить нечего"
			if b.AmountMicros < 0 {
				b.Nothing = fmt.Sprintf("выплачено вперёд %s: платить нечего, аванс закроют следующие дни", money.Micros(-b.AmountMicros).Cents())
			}
		}
	}
	if b.Checks.Stale {
		f.add("stale", true, "данные несвежие: таблицы прочитаны %s, долги сведены %s — дни могли доехать после", orNever(b.Checks.LastSheetsCollectAt), orNever(b.Checks.LastRebuildAt))
	}
	tabFlags(tabs, unpaid, f)
	if b.ToPayMicros != nil {
		if err := toPayFlags(ctx, tx, &b, f); err != nil {
			return b, err
		}
	}
	if err := unenteredFlags(ctx, tx, slug, oldest, f); err != nil {
		return b, err
	}
	pages, err := hub.ReadReportPages(ctx, tx)
	if err != nil {
		return b, err
	}
	if err := hubFlags(ctx, tx, &b, card, pages, now, f); err != nil {
		return b, err
	}
	periodTo := ""
	if b.Period != nil {
		periodTo = b.Period.To
	}
	potBlockers, potNotes, err := hub.PotPayoutProblems(ctx, tx, slug, periodTo, pages, now)
	if err != nil {
		return b, err
	}
	for _, problem := range potBlockers {
		f.add("hub_pots", true, "%s", problem)
	}
	for _, note := range potNotes {
		f.add("hub_pots", false, "%s (не блокирует: все неоплаченные дни до даты переключения общаков)", note)
	}
	if err := unresolvedFlags(ctx, tx, b.AccrualFrom, res, card, f); err != nil {
		return b, err
	}
	pending, err := OpenChanges(ctx, tx, slug)
	if err != nil {
		return b, err
	}
	b.PendingChanges = pendingOut(pending)
	for _, c := range pending {
		decision := "apply|dismiss"
		if c.removedPot {
			decision = "apply"
		}
		f.add("pending_change", true, "изменение %d за выплаченный день %s (%s): проведено %s, по отчёту %s — %s; решить: ledger payroll change %s %d",
			c.ID, ddmm(c.Date), c.Model, money.Micros(c.PostedMicros).Cents(), money.Micros(c.NewMicros).Cents(), c.ReasonText, decision, c.ID)
	}
	sort.SliceStable(b.Flags, func(i, j int) bool { return b.Flags[i].Blocker && !b.Flags[j].Blocker })
	return b, tx.Commit()
}

// toPayFlags compare the debt with «К выплате» of the tabs. From the switch to a source after the sheets on the sheet
// is a mirror: what it governs — the debt with the switch's days the payouts have not paid in full as the sheet has
// them (unpaidMirror, as the check of the debts) — must equal «К выплате»; the days where the mirror and the source
// differ are a note, not a blocker.
func toPayFlags(ctx context.Context, q ledger.Querier, b *PayoutBrief, f *flagger) error {
	governed, what := b.AmountMicros, "долг"
	after, source, err := AfterFrom(ctx, q)
	if err != nil {
		return err
	}
	var differ []MirrorDay
	if after != "" {
		m, err := unpaidMirror(ctx, q, after, b.Slug)
		if err != nil {
			return err
		}
		if ms := m[b.Slug]; ms != nil {
			books, sheet := ms.total()
			governed += int64(sheet - books)
			differ = ms.days(b.Slug, b.Name)
		}
		what = "долг с днями с " + ddmm(after) + " по таблице"
	}
	openNet, err := openClawbackNetOf(ctx, q, b.Slug)
	if err != nil {
		return err
	}
	if openNet != 0 {
		governed -= openNet
	}
	diff := governed - *b.ToPayMicros
	switch {
	case diff > int64(tolerance) || diff < -int64(tolerance):
		f.add("to_pay", true, "%s %s ≠ «К выплате» вкладок %s: разница %s — сначала понять, откуда", what, money.Micros(governed).Cents(),
			money.Micros(*b.ToPayMicros).Cents(), signedCents(diff))
	case diff >= 10_000 || diff <= -10_000:
		f.add("to_pay", false, "%s %s, «К выплате» вкладок %s: разница %s в пределах округления таблиц", what, money.Micros(governed).Cents(),
			money.Micros(*b.ToPayMicros).Cents(), signedCents(diff))
	}
	if openNet != 0 {
		f.add("clawbacks_sheet", false, "открытые вычеты/возвраты чарджбэков (%s) учтены в сумме к выплате и не отражаются в Google-таблице", signedCents(openNet))
	}
	if len(differ) > 0 {
		parts := make([]string, len(differ))
		for i, d := range differ {
			parts[i] = fmt.Sprintf("%s таблица %s, %s %s", ddmm(d.Date), money.Micros(d.SheetMicros).Cents(), shortSource(source),
				money.Micros(d.BooksMicros).Cents())
		}
		f.add("mirror", false, "с %s начисляют %s, таблица — зеркало и расходится с ними: %s", ddmm(after), sourceName(source),
			strings.Join(parts, "; "))
	}
	return nil
}

type flagger struct {
	b    *PayoutBrief
	seen map[string]bool
}

// once adds a flag the first time its key comes.
func (f *flagger) once(key, kind string, blocker bool, format string, args ...any) {
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	if !f.seen[key] {
		f.seen[key] = true
		f.add(kind, blocker, format, args...)
	}
}

func (f *flagger) add(kind string, blocker bool, format string, args ...any) {
	f.b.Flags = append(f.b.Flags, PrepareFlag{Kind: kind, Blocker: blocker, Text: fmt.Sprintf(format, args...)})
	if blocker {
		f.b.Blockers++
	}
}

func prepareTabs(ctx context.Context, q ledger.Querier, slug string) (map[string]*prepTab, error) {
	rows, err := q.QueryContext(ctx, `SELECT t.model, t.name, t.status, COALESCE(t.error, ''), t.fetched_at, t.rate, t.listed,
		COALESCE(tb.status, ''), COALESCE(tb.error, '')
		FROM payroll_tabs t LEFT JOIN payroll_tables tb ON tb.model = t.model WHERE t.person = ? ORDER BY t.model, t.name`, slug)
	if err != nil {
		return nil, err
	}
	out := map[string]*prepTab{}
	for rows.Next() {
		var t prepTab
		var rate sql.NullFloat64
		if err := rows.Scan(&t.model, &t.name, &t.status, &t.errText, &t.fetchedAt, &rate, &t.listed, &t.tableStatus, &t.tableErr); err != nil {
			rows.Close()
			return nil, err
		}
		if rate.Valid {
			t.rate = &rate.Float64
		}
		out[tabKey(t.model, t.name)] = &t
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	terms, err := loadTerms(ctx, q, slug)
	if err != nil {
		return nil, err
	}
	for _, t := range terms {
		if tab := out[tabKey(t.Model, t.Name)]; tab != nil {
			tab.shiftFix = t.ShiftFix
		}
	}
	return out, nil
}

func prepareUnpaid(ctx context.Context, q ledger.Querier, slug string) ([]prepUnpaid, error) {
	rows, err := q.QueryContext(ctx, `SELECT kind, date, model, name, source, amount, paid, unpaid FROM payable_days
		WHERE person = ? AND unpaid > 0 ORDER BY seq`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []prepUnpaid
	for rows.Next() {
		var u prepUnpaid
		if err := rows.Scan(&u.kind, &u.date, &u.model, &u.name, &u.source, &u.amount, &u.paid, &u.unpaid); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// prepareCells reads the person's days from the oldest unpaid one on, by "<model>/<name>:<date>" — the sheet's cells of
// a day the sheet accrued, and under "<model>/<name>:<date>:facts" Hub's net of the person's shares by page of a day
// the facts accrued, in the sheet's week block where the sheet still has the day (the owner marks it there), else in
// the Monday's.
func prepareCells(ctx context.Context, q ledger.Querier, slug, from string, unpaid []prepUnpaid) (map[string]prepCells, error) {
	out := map[string]prepCells{}
	if from == "" {
		return out, nil
	}
	if err := sheetCells(ctx, q, slug, from, out); err != nil {
		return nil, err
	}
	for _, source := range []string{SourceFacts, SourceReports} {
		var to string
		for _, u := range unpaid {
			if u.source == source {
				to = max(to, u.date)
			}
		}
		if to == "" {
			continue
		}
		cells, err := sourceCells(ctx, q, source, from, to)
		if err != nil {
			return nil, err
		}
		for _, u := range unpaid {
			if u.source != source {
				continue
			}
			f := cells[slug+"\x00"+ledger.Slug(u.model)+"\x00"+u.date]
			c := prepCells{week: weekOfDate(u.date), pages: f.pages, pots: f.pots, value: f.value, hasShift: f.hasShift}

			if sh, ok := out[tabKey(u.model, u.name)+":"+u.date]; ok {
				c.week = sh.week
			}
			if c.pages == nil {
				c.pages = []PayoutPage{}
			}
			out[tabKey(u.model, u.name)+":"+u.date+suffixOf(source)] = c
		}
		if source == SourceReports {
			if err := bookedReportCells(ctx, q, slug, from, to, out); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// Use the basis that priced the booked amount, including for a wholly unpaid held day.
func bookedReportCells(ctx context.Context, q ledger.Querier, person, from, to string, out map[string]prepCells) error {
	rows, err := q.QueryContext(ctx, `SELECT b.tab,b.day,b.hub_pots,b.net_micros,b.rate,b.fix_micros,b.pages
        FROM v_booked_report_days b JOIN settings s ON s.key='pot_shares_hub_from' AND s.value<>'' AND b.day>=s.value
        WHERE b.entry_id IN (SELECT entry_id FROM lines WHERE account='payable:'||?) AND b.person=? AND b.day BETWEEN ? AND ?`, person, person, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var tab, day, pots string
		var pages *string
		var net int64
		var terms dayTerms
		if err := rows.Scan(&tab, &day, &pots, &net, &terms.rate, &terms.fixMicros, &pages); err != nil {
			return err
		}
		key := tab + ":" + day + suffixOf(SourceReports)
		c, ok := out[key]
		if !ok {
			continue
		}
		var parts []hub.PotShare
		if err := json.Unmarshal([]byte(pots), &parts); err != nil {
			return err
		}
		c.pots = nil
		for _, part := range parts {
			c.pots = append(c.pots, payoutPot(part, terms.rate))
		}
		c.value, c.bookedTerms = net, &terms
		if pages != nil {
			c.pages, err = reportPages(*pages)
			if err != nil {
				return err
			}
		}
		out[key] = c
	}
	return rows.Err()
}

func sheetCells(ctx context.Context, q ledger.Querier, slug, from string, out map[string]prepCells) error {
	rows, err := q.QueryContext(ctx, `SELECT model, name, date, week, pages FROM payroll_days WHERE person = ? AND date >= ?`, slug, from)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var model, name, date, pages string
		var c prepCells
		if err := rows.Scan(&model, &name, &date, &c.week, &pages); err != nil {
			return err
		}
		if c.pages, err = sheetPages(pages); err != nil {
			return fmt.Errorf("payroll_days %s/%s %s: pages: %w", model, name, date, err)
		}
		if c.pages == nil {
			c.pages = []PayoutPage{}
		}
		for _, pg := range c.pages {
			c.value += pg.RevenueMicros
		}
		out[tabKey(model, name)+":"+date] = c
	}
	return rows.Err()
}

type memo struct {
	date   string
	amount int64
	text   string
	used   bool
}

type prepClawback struct {
	kind       string // deduct, restore
	reportDate string
	tabModel   string
	fanName    string
	baseMicros int64
	rate       float64
	unpaid     int64
}

func prepareClawbacks(ctx context.Context, q ledger.Querier, slug string) ([]prepClawback, error) {
	rows, err := q.QueryContext(ctx, `SELECT pc.kind, pc.report_date, pc.tab_model,
		COALESCE(hc.fan_name, ''), COALESCE(hc.applied_base_micros, 0), COALESCE(hc.rate, 0), pc.unpaid
		FROM payable_clawbacks pc
		LEFT JOIN hub_clawbacks hc ON hc.id = pc.clawback_id
		WHERE pc.person = ? AND pc.unpaid <> 0
		ORDER BY pc.kind, pc.tab_model, pc.report_date, pc.entry_id`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []prepClawback
	for rows.Next() {
		var c prepClawback
		if err := rows.Scan(&c.kind, &c.reportDate, &c.tabModel, &c.fanName, &c.baseMicros, &c.rate, &c.unpaid); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func formatFanCounts(fans []string) string {
	counts := map[string]int{}
	var order []string
	for _, fn := range fans {
		fn = strings.TrimSpace(fn)
		if fn == "" {
			continue
		}
		if _, ok := counts[fn]; !ok {
			order = append(order, fn)
		}
		counts[fn]++
	}
	if len(order) == 0 {
		return ""
	}
	parts := make([]string, 0, len(order))
	for _, fn := range order {
		if counts[fn] > 1 {
			parts = append(parts, fmt.Sprintf("%s ×%d", fn, counts[fn]))
		} else {
			parts = append(parts, fn)
		}
	}
	return strings.Join(parts, ", ")
}

func clawbackPrepareLines(items []prepClawback) []*PrepareLine {
	if len(items) == 0 {
		return nil
	}
	type grpKey struct {
		kind, model, reportDate string
	}
	type grp struct {
		key       grpKey
		fans      []string
		baseSum   int64
		paySum    int64
		rate      float64
		mixedRate bool
		hasRate   bool
	}
	groups := map[grpKey]*grp{}
	var order []grpKey
	for _, it := range items {
		k := grpKey{kind: it.kind, model: it.tabModel, reportDate: it.reportDate}
		g := groups[k]
		if g == nil {
			g = &grp{key: k}
			groups[k] = g
			order = append(order, k)
		}
		if it.fanName != "" {
			g.fans = append(g.fans, it.fanName)
		}
		g.baseSum += it.baseMicros
		g.paySum += it.unpaid
		if it.rate > 0 {
			if !g.hasRate {
				g.rate, g.hasRate = it.rate, true
			} else if math.Abs(g.rate-it.rate) > 1e-9 {
				g.mixedRate = true
			}
		}
	}
	var out []*PrepareLine
	for _, k := range order {
		g := groups[k]
		fanStr := formatFanCounts(g.fans)
		l := &PrepareLine{
			From:      k.reportDate,
			To:        k.reportDate,
			PayMicros: g.paySum,
		}
		shown := int64(money.RoundCents(money.Micros(g.paySum)))
		if k.kind == "deduct" {
			l.Kind = LineDeduction
			head := fmt.Sprintf("вычет чарджбэки %s", ddmm(k.reportDate))
			if fanStr != "" {
				head += " (" + fanStr + ")"
			}
			// The formula is printed only when it holds to the cent: the open part (a departed person's waived part, a
			// delta after a settled deduction) is not the whole base × rate.
			expected := int64(money.RoundCents(money.Micros(math.Round(float64(g.baseSum) * g.rate))))
			if g.hasRate && !g.mixedRate && g.baseSum > 0 && abs(expected-abs(shown)) < 10_000 {
				rateStr := strconv.FormatFloat(money.RoundN(g.rate*100, 6), 'f', -1, 64) + "%"
				l.Text = fmt.Sprintf("%s: %s × %s = −%s", head, money.Micros(g.baseSum).Cents(), rateStr, amt(abs(shown)))
			} else {
				l.Text = fmt.Sprintf("%s: −%s", head, amt(abs(shown)))
			}
		} else {
			l.Kind = LineRestore
			if fanStr != "" {
				l.Text = fmt.Sprintf("возврат вычета %s (%s: чарджбэк отменён): +%s", ddmm(k.reportDate), fanStr, amt(abs(shown)))
			} else {
				l.Text = fmt.Sprintf("возврат вычета %s (чарджбэк отменён): +%s", ddmm(k.reportDate), amt(abs(shown)))
			}
		}
		out = append(out, l)
	}
	return out
}

// prepareMemos reads the manual postings on the person's debt (kind other in payable_days) with their memos.
func prepareMemos(ctx context.Context, q ledger.Querier, slug string) ([]*memo, error) {
	rows, err := q.QueryContext(ctx, `SELECT substr(e.effective_at, 1, 10), -l.amount, e.memo
		FROM lines l CROSS JOIN entries e ON e.id = l.entry_id
		WHERE l.account = ? AND l.amount < 0 AND e.kind NOT IN (?, ?, ?, ?) AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM entries r WHERE r.reverses_id = e.id)
		ORDER BY e.id, l.id`, "payable:"+slug, KindAccrual, KindOpening, KindClawback, KindClawbackRestore)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*memo
	for rows.Next() {
		var m memo
		if err := rows.Scan(&m.date, &m.amount, &m.text); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// prepareLines turns the unpaid days into lines: per tab, the fully unpaid days of each week block as one
// line (split when rate or shift fix changes mid-week), a partly paid day as its own remainder; then the opening,
// manual postings and what the days do not explain. The pays add up to amount. Each line shows its own pay in cents,
// so a formula agrees with a calculator; when these cents miss the amount in cents, a rounding line at the end shows
// by how much.
func prepareLines(unpaid []prepUnpaid, clawbacks []prepClawback, cells map[string]prepCells, pt prepTerms, amount int64, accrualFrom string,
	memos []*memo, f *flagger) []PrepareLine {
	type weekDay struct {
		day      PrepareDay
		terms    dayTerms
		hasShift bool
	}
	type weekGroup struct {
		model, tab, source, week string
		days                     []weekDay
	}
	type weekMeta struct {
		terms     dayTerms
		shiftDays int
	}
	byTab := map[string][]*PrepareLine{}
	weeks := map[string]*weekGroup{} // "<model>/<name>:<week>:<source>"
	var weekOrder []string
	var tail []*PrepareLine
	var total int64
	for _, u := range unpaid {
		total += u.unpaid
		switch u.kind {
		case "opening":
			tail = append(tail, &PrepareLine{Kind: LineOpening, From: u.date, To: u.date, PayMicros: u.unpaid})
		case "day":
			key := tabKey(u.model, u.name)
			source, cellKey := "", key+":"+u.date
			if u.source == SourceFacts || u.source == SourceReports {
				source, cellKey = u.source, cellKey+suffixOf(u.source)
			}
			c, ok := cells[cellKey]
			day := PrepareDay{Date: u.date, Pages: c.pages, Pots: c.pots, ValueMicros: c.value, PayMicros: u.unpaid, Source: source}
			switch {
			case !ok:
				day.Pages = []PayoutPage{}
				byTab[key] = append(byTab[key], &PrepareLine{Kind: LineDay, Model: u.model, Tab: u.name, Source: source, From: u.date, To: u.date,
					Days: []PrepareDay{day}, PayMicros: u.unpaid})
				f.add("no_cells", false, "%s %s: долг %s за день, которого во вкладке больше нет", u.model, ddmm(u.date), money.Micros(u.unpaid).Cents())
			case u.paid > 0:
				byTab[key] = append(byTab[key], &PrepareLine{Kind: LineRemainder, Model: u.model, Tab: u.name, Source: source, Week: c.week,
					From: u.date, To: u.date, Days: []PrepareDay{day}, PayMicros: u.unpaid})
			default:
				// The sheet's days and the facts'/reports' of one block are separate lines: their cells are not the same numbers.
				wk := key + ":" + c.week + ":" + source
				g := weeks[wk]
				if g == nil {
					g = &weekGroup{model: u.model, tab: u.name, source: source, week: c.week}
					weeks[wk] = g
					weekOrder = append(weekOrder, wk)
				}
				hasShift := c.hasShift
				if source == SourceReports {
					hasShift = len(day.Pages) > 0
				}
				terms := pt.forDay(u.model, u.name, u.date, source)
				if c.bookedTerms != nil {
					terms = *c.bookedTerms
				}
				g.days = append(g.days, weekDay{day: day, terms: terms, hasShift: hasShift})
			}
		default:
			l := &PrepareLine{Kind: LineOther, From: u.date, To: u.date, PayMicros: u.unpaid}
			text := ""
			for _, m := range memos {
				if !m.used && m.date == u.date && m.amount == u.amount {
					m.used, text = true, m.text
					break
				}
			}
			tail = append(tail, l)
			if text != "" {
				text = " («" + text + "»)"
			}
			f.add("manual", false, "ручная проводка на долг %s: +%s%s — в сообщении впиши, за что", ddmm(u.date), money.Micros(u.unpaid).Cents(), text)
		}
	}
	meta := map[*PrepareLine]weekMeta{}
	for _, wk := range weekOrder {
		g := weeks[wk]
		sort.SliceStable(g.days, func(i, j int) bool { return g.days[i].day.Date < g.days[j].day.Date })
		key := tabKey(g.model, g.tab)
		var cur *PrepareLine
		var curMeta weekMeta
		for _, wd := range g.days {
			if cur == nil || !sameDayTerms(curMeta.terms, wd.terms) {
				cur = &PrepareLine{
					Kind:   LineWeek,
					Model:  g.model,
					Tab:    g.tab,
					Source: g.source,
					Week:   g.week,
					From:   wd.day.Date,
					To:     wd.day.Date,
					Rate:   wd.terms.rate,
				}
				curMeta = weekMeta{terms: wd.terms}
				byTab[key] = append(byTab[key], cur)
			}
			cur.Days = append(cur.Days, wd.day)
			cur.From, cur.To = min(cur.From, wd.day.Date), max(cur.To, wd.day.Date)
			cur.PayMicros += wd.day.PayMicros
			if wd.hasShift {
				curMeta.shiftDays++
			}
			meta[cur] = curMeta
		}
	}
	for _, cl := range clawbackPrepareLines(clawbacks) {
		total += cl.PayMicros
		tail = append(tail, cl)
	}
	if total != amount {
		tail = append(tail, &PrepareLine{Kind: LineUnsplit, PayMicros: amount - total})
		f.add("fifo", true, "дни долга (payable_days) дают %s, а долг %s: свод не пересобран после проводки — ledger payroll rebuild",
			money.Micros(total).Cents(), money.Micros(amount).Cents())
	}

	keys := make([]string, 0, len(byTab))
	for k := range byTab {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var lines []*PrepareLine
	for _, k := range keys {
		list := byTab[k]
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].From != list[j].From {
				return list[i].From < list[j].From
			}
			return list[i].Kind == LineRemainder && list[j].Kind != LineRemainder
		})
		lines = append(lines, list...)
	}
	sort.SliceStable(tail, func(i, j int) bool {
		rank := map[string]int{LineOpening: 0, LineOther: 1, LineDeduction: 2, LineRestore: 3, LineUnsplit: 4}
		if rank[tail[i].Kind] != rank[tail[j].Kind] {
			return rank[tail[i].Kind] < rank[tail[j].Kind]
		}
		return tail[i].From < tail[j].From
	})
	lines = append(lines, tail...)

	var shown int64
	out := make([]PrepareLine, 0, len(lines)+1)
	for _, l := range lines {
		l.ShownMicros = int64(money.RoundCents(money.Micros(l.PayMicros)))
		shown += l.ShownMicros
		switch l.Kind {
		case LineWeek:
			m := meta[l]
			weekText(l, pt.tabs[tabKey(l.Model, l.Tab)], m.terms, m.shiftDays, f)
		case LineRemainder:
			l.Text = fmt.Sprintf("остаток за %s: %s", ddmm(l.From), amt(l.ShownMicros))
		case LineDay:
			l.Text = fmt.Sprintf("%s: %s", ddmm(l.From), amt(l.ShownMicros))
		}
		switch l.Kind {
		case LineWeek, LineRemainder, LineDay:
			l.Text += potText(l.Days)
		case LineOpening:
			l.Text = fmt.Sprintf("старый долг: %s — дни до %s", signedAmt(l.ShownMicros), ddmm(accrualFrom))
		case LineOther:
			l.Text = fmt.Sprintf("поправка %s: %s — {за что}", ddmm(l.From), signedAmt(l.ShownMicros))
		case LineUnsplit:
			l.Text = fmt.Sprintf("прочее: %s — {за что}", signedAmt(l.ShownMicros))
		}
		out = append(out, *l)
	}
	if d := int64(money.RoundCents(money.Micros(amount))) - shown; d != 0 {
		out = append(out, PrepareLine{Kind: LineRounding, ShownMicros: d, Text: "округление долей цента: " + signedAmt(d)})
	}
	return out
}

// withAdvanceLine adds the advance (adv < 0) as its own line to lines made for amount − adv, and makes the rounding line
// the difference to amount again.
func withAdvanceLine(lines []PrepareLine, adv, amount int64) []PrepareLine {
	shownAdv := int64(money.RoundCents(money.Micros(adv)))
	out := make([]PrepareLine, 0, len(lines)+2)
	var shown int64
	for _, l := range lines {
		if l.Kind == LineRounding {
			continue
		}
		out = append(out, l)
		shown += l.ShownMicros
	}
	out = append(out, PrepareLine{Kind: LineOther, PayMicros: adv, ShownMicros: shownAdv,
		Text: fmt.Sprintf("выплачено вперёд: −%s", amt(abs(shownAdv)))})
	shown += shownAdv
	if d := int64(money.RoundCents(money.Micros(amount))) - shown; d != 0 {
		out = append(out, PrepareLine{Kind: LineRounding, ShownMicros: d, Text: "округление долей цента: " + signedAmt(d)})
	}
	return out
}

// potText says the pot shares in the days of a line: « (в т.ч. общак <название>: база X)», with the date when the line
// has several days.
func potText(days []PrepareDay) string {
	var parts []string
	for _, d := range days {
		for _, p := range d.Pots {
			when := ""
			if len(days) > 1 {
				when = " " + ddmm(d.Date)
			}
			if p.DistributionID != 0 && p.Rate != nil {
				pay := money.ShareRate(p.RevenueMicros, *p.Rate)
				parts = append(parts, fmt.Sprintf("общак %s, раздача %d: доля базы %s (%s) × %s%% = %s%s", p.Name, p.DistributionID, cellNum(p.RevenueMicros), p.Basis, strconv.FormatFloat(money.RoundN(*p.Rate*100, 6), 'f', -1, 64), cellNum(pay), when))
				continue
			}
			parts = append(parts, fmt.Sprintf("общак %s%s: база %s", p.Name, when, cellNum(p.RevenueMicros)))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " (в т.ч. " + strings.Join(parts, "; ") + ")"
}

// weekText writes «дд–дд.мм: a+b+… = база × ставка% = зп». For sheet days a positive pay above base × rate is
// the fix when the tab has «Фикс/см»; for reports and facts days it is checked against the actual shift fixes of
// worked days in the line (a pot-only day or non-shift sale gets no fix). Any other difference is shown explicitly
// and flagged.
func weekText(l *PrepareLine, tab *prepTab, terms dayTerms, shiftDays int, f *flagger) {
	sort.Slice(l.Days, func(i, j int) bool { return l.Days[i].Date < l.Days[j].Date })
	var base int64
	values := make([]string, len(l.Days))
	for i, d := range l.Days {
		base += d.ValueMicros
		values[i] = cellNum(d.ValueMicros)
	}
	l.BaseMicros = &base
	sum := cellNum(base)
	if len(values) > 1 {
		sum = strings.Join(values, "+") + " = " + sum
	}
	when := span(l.From, l.To)
	if l.Rate == nil {
		l.Text = fmt.Sprintf("%s: %s, зп %s", when, sum, amt(l.ShownMicros))
		if tab == nil {
			f.once("no_rate:"+tabKey(l.Model, l.Tab), "no_rate", false, "%s: нет ставки (ни в реестре хаба, ни в шапке вкладки) — строки без формулы", l.Model)
		} else {
			f.once("no_rate:"+tabKey(l.Model, l.Tab), "no_rate", false, "%s: в шапке вкладки нет «Ставка %%» — строки без формулы", l.Model)
		}
		return
	}
	var rawPct money.Micros
	if terms.shareBP != nil {
		rawPct = money.Micros(money.ShareBP(base, *terms.shareBP))
	} else {
		rawPct = money.Micros(money.ShareRate(base, *l.Rate))
	}
	pct := int64(money.RoundCents(rawPct))
	rate := strconv.FormatFloat(money.RoundN(*l.Rate*100, 6), 'f', -1, 64) + "%"
	l.ExtraMicros = l.ShownMicros - pct
	if l.Source == "" {
		switch {
		case l.ExtraMicros == 0:
			l.Text = fmt.Sprintf("%s: %s × %s = %s", when, sum, rate, amt(l.ShownMicros))
		case terms.fixMicros > 0 && l.ExtraMicros > 0:
			l.Text = fmt.Sprintf("%s: %s × %s + фикс %s = %s", when, sum, rate, amt(l.ExtraMicros), amt(l.ShownMicros))
		default:
			sign := "+"
			if l.ExtraMicros < 0 {
				sign = "−"
			}
			l.Text = fmt.Sprintf("%s: %s × %s %s %s = %s", when, sum, rate, sign, amt(abs(l.ExtraMicros)), amt(l.ShownMicros))
			f.add("formula", false, "%s %s: зп по таблице %s, а %s × %s = %s — проверь блок, в строке разница %s", l.Model, when,
				amt(l.ShownMicros), cellNum(base), rate, amt(pct), signedAmt(l.ExtraMicros))
		}
		return
	}
	expectedFix := int64(shiftDays) * terms.fixMicros
	expectedTotal := int64(money.RoundCents(rawPct + money.Micros(expectedFix)))
	diff := l.ShownMicros - expectedTotal
	switch {
	case diff == 0 && l.ExtraMicros == 0:
		l.Text = fmt.Sprintf("%s: %s × %s = %s", when, sum, rate, amt(l.ShownMicros))
	case diff == 0 && l.ExtraMicros > 0:
		l.Text = fmt.Sprintf("%s: %s × %s + фикс %s = %s", when, sum, rate, amt(l.ExtraMicros), amt(l.ShownMicros))
	default:
		if l.ExtraMicros == 0 {
			l.Text = fmt.Sprintf("%s: %s × %s = %s", when, sum, rate, amt(l.ShownMicros))
		} else {
			sign := "+"
			if l.ExtraMicros < 0 {
				sign = "−"
			}
			l.Text = fmt.Sprintf("%s: %s × %s %s %s = %s", when, sum, rate, sign, amt(abs(l.ExtraMicros)), amt(l.ShownMicros))
		}
		if expectedFix > 0 {
			f.add("formula", false, "%s %s: начислено %s, а %s × %s + фикс %s = %s — проверь блок, в строке разница %s", l.Model, when,
				amt(l.ShownMicros), cellNum(base), rate, amt(int64(money.RoundCents(money.Micros(expectedFix)))), amt(expectedTotal), signedAmt(diff))
		} else {
			f.add("formula", false, "%s %s: начислено %s, а %s × %s = %s — проверь блок, в строке разница %s", l.Model, when,
				amt(l.ShownMicros), cellNum(base), rate, amt(expectedTotal), signedAmt(diff))
		}
	}
}

// prepareBlocks lists the week blocks the lines pay to the end.
func prepareBlocks(lines []PrepareLine, today string) []PrepareBlock {
	byKey := map[string]*PrepareBlock{}
	var keys []string
	for _, l := range lines {
		if l.Kind == LineRounding || l.Week == "" {
			continue
		}
		k := tabKey(l.Model, l.Tab) + ":" + l.Week
		b := byKey[k]
		if b == nil {
			b = &PrepareBlock{Model: l.Model, Tab: l.Tab, Week: l.Week, From: l.From, To: l.To, WeekOver: addDays(l.Week, 6) < today}
			byKey[k] = b
			keys = append(keys, k)
		}
		b.From, b.To = min(b.From, l.From), max(b.To, l.To)
	}
	sort.Strings(keys)
	out := make([]PrepareBlock, 0, len(keys))
	for _, k := range keys {
		out = append(out, *byKey[k])
	}
	return out
}

// prepareMessage is the template of the finance skill, «Сообщение работнику об оплате», in lower case: the
// period, the lines per tab, the corrections, the total and the placeholder of the amount sent.
func prepareMessage(lines []PrepareLine, amount int64) string {
	from, to := "", ""
	opening := ""
	groups := 0
	for i, l := range lines {
		if l.Model != "" && (i == 0 || tabKey(lines[i-1].Model, lines[i-1].Tab) != tabKey(l.Model, l.Tab)) {
			groups++
		}
		switch l.Kind {
		case LineOpening:
			opening = l.To
		case LineUnsplit, LineRounding, LineDeduction, LineRestore: // no shift days
		default:
			if from == "" || l.From < from {
				from = l.From
			}
			to = max(to, l.To)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "закинул зп, %s usdt\n", TransferPlaceholder)
	if from != "" {
		fmt.Fprintf(&b, "период %s\n", span(from, to))
	} else if opening != "" {
		fmt.Fprintf(&b, "период по %s\n", ddmm(opening))
	}
	prev := ""
	tail := false
	for _, l := range lines {
		if l.Model != "" {
			if k := tabKey(l.Model, l.Tab); k != prev {
				fmt.Fprintf(&b, "\n%s\n", strings.ToLower(l.Model))
				prev = k
			}
		} else if !tail {
			tail = true
			if groups != 1 {
				b.WriteString("\n")
			}
		}
		if l.Kind == LineDeduction || l.Kind == LineRestore {
			// Preserve fan names' original case; the Russian prefix is already lowercase.
			b.WriteString(l.Text + "\n")
		} else {
			b.WriteString(strings.ToLower(l.Text) + "\n")
		}
	}
	if !tail && groups != 1 {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "итого %s → %s\n\nчекни что дошло", amt(int64(money.RoundCents(money.Micros(amount)))), TransferPlaceholder)
	return b.String()
}

// suggest rounds the amount to the dollar, the way the owner usually pays.
func suggest(amount int64) *PrepareSuggestion {
	s := &PrepareSuggestion{TransferMicros: (amount + money.Scale/2) / money.Scale * money.Scale}
	diff := s.TransferMicros - amount
	switch {
	case diff > 0:
		s.AboveTableMicros = diff
		s.Note = fmt.Sprintf("до доллара вверх на %s: в журнал отдельной строкой {сверх таблицы: %s}", money.Micros(diff).Cents(), money.Micros(diff).Cents())
	case diff < 0:
		s.Note = fmt.Sprintf("до доллара вниз на %s: остаток останется долгом", money.Micros(-diff).Cents())
	default:
		s.Note = "сумма ровная"
	}
	return s
}

// unfinished flags a paid day whose shift is still on: «незавершённую смену не включать».
func unfinished(lines []PrepareLine, card Person, now time.Time, f *flagger) {
	sl, haveSlot := parseSlot(card.Schedule)
	seen := map[string]bool{}
	for _, l := range lines {
		for _, d := range l.Days {
			if seen[d.Date] {
				continue
			}
			seen[d.Date] = true
			date, err := time.ParseInLocation(ts.DateLayout, d.Date, ts.MSK)
			if err != nil {
				continue
			}
			if haveSlot {
				if _, end := sl.window(date); end.After(now) {
					f.add("unfinished", true, "смена %s ещё идёт (до %s): этот день платить рано", ddmm(d.Date), end.In(ts.MSK).Format("15:04 02.01"))
				}
			} else if d.Date >= ts.Date(now) {
				f.add("unfinished", false, "день %s — сегодня, а графика в карточке нет: смена могла не кончиться", ddmm(d.Date))
			}
		}
	}
}

// tabFlags: a tab or table in error, and a tab gone from the lists that still holds unpaid days.
func tabFlags(tabs map[string]*prepTab, unpaid []prepUnpaid, f *flagger) {
	keys := make([]string, 0, len(tabs))
	for k := range tabs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	tables := map[string]bool{}
	for _, k := range keys {
		t := tabs[k]
		if t.tableStatus == "error" && !tables[t.model] {
			tables[t.model] = true
			f.add("table_error", true, "таблица %s не прочитана: список вкладок неизвестен — %s", t.model, t.tableErr)
		}
		if t.status != "ok" {
			f.add("tab_error", true, "вкладка %s в ошибке: дни и «К выплате» от последнего удачного разбора — %s", t.model, t.errText)
		}
		if !t.listed {
			n, sum := 0, int64(0)
			for _, u := range unpaid {
				if u.kind == "day" && tabKey(u.model, u.name) == k {
					n++
					sum += u.unpaid
				}
			}
			if n > 0 {
				f.add("tab_unlisted", true, "вкладки %s нет в списках «Итого» и «Неактивные»: её %d дн. на %s держатся на чтении %s — решить, платить ли",
					t.model, n, money.Micros(sum).Cents(), t.fetchedAt)
			}
		}
	}
}

// unenteredFlags: «не занесено» on or after the oldest unpaid day (all of it when nothing is owed). A day
// the hub shows money for is a blocker, saying whether it is the person's own sales by the facts or the page money of
// their slot; a day it could not prove is a note per tab. From the switch to Hub's facts on, a day the facts did not
// accrue (week not proven, no Hub user, no rate) is a blocker: the debt may lack it.
func unenteredFlags(ctx context.Context, q ledger.Querier, slug, from string, f *flagger) error {
	// A day the facts or the reports did not accrue counts whatever the oldest unpaid day: it is not in the debt at all.
	rows, err := q.QueryContext(ctx, `SELECT model, date, page, status, COALESCE(reason, ''), net_mills, share FROM payroll_unentered
		WHERE person = ? AND (date >= ? OR (status = 'unknown' AND (reason LIKE ? || '%' OR reason LIKE ? || '%' OR reason LIKE ? || '%')))
		ORDER BY model, date, page`, slug, from, reasonPending, reasonReportPending, reasonShiftNoReport)
	if err != nil {
		return err
	}
	type day struct {
		model, date string
		pages       []string
		net         int64
		share       float64
		noShare     bool
		facts       bool // counted from Hub's team facts, not the slot
	}
	var days []*day
	var pending []string                 // the days from the switch to Hub's facts the facts did not accrue
	var reportPending, noReport []string // the same of the reports, and the shifts without a report
	unknown := map[string][]string{}     // model → dates
	reason := map[string]string{}
	var models []string
	for rows.Next() {
		var model, date, page, status, why string
		var net sql.NullInt64
		var share sql.NullFloat64
		if err := rows.Scan(&model, &date, &page, &status, &why, &net, &share); err != nil {
			rows.Close()
			return err
		}
		if status != "ok" && strings.HasPrefix(why, reasonPending) {
			pending = append(pending, fmt.Sprintf("%s %s: %s", model, ddmm(date), strings.TrimPrefix(strings.TrimPrefix(why, reasonPending), ": ")))
			continue
		}
		if status != "ok" && strings.HasPrefix(why, reasonReportPending) {
			reportPending = append(reportPending, fmt.Sprintf("%s %s: %s", model, ddmm(date),
				strings.TrimPrefix(strings.TrimPrefix(why, reasonReportPending), ": ")))
			continue
		}
		if status != "ok" && strings.HasPrefix(why, reasonShiftNoReport) {
			noReport = append(noReport, fmt.Sprintf("%s %s: %s", model, ddmm(date), strings.TrimPrefix(strings.TrimPrefix(why, reasonShiftNoReport), ": ")))
			continue
		}
		if status != "ok" {
			if _, ok := unknown[model]; !ok {
				models = append(models, model)
				reason[model] = why
			}
			if l := unknown[model]; len(l) == 0 || l[len(l)-1] != ddmm(date) {
				unknown[model] = append(l, ddmm(date))
			}
			continue
		}
		if n := len(days); n == 0 || days[n-1].model != model || days[n-1].date != date {
			days = append(days, &day{model: model, date: date})
		}
		d := days[len(days)-1]
		d.pages = append(d.pages, page)
		d.facts = d.facts || strings.HasPrefix(why, reasonFacts)
		d.net += net.Int64 * 1000
		if share.Valid {
			d.share += share.Float64
		} else {
			d.noShare = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, d := range days {
		share := "доля ≈ " + money.FromFloat(d.share).Cents()
		if d.noShare {
			share = "доля не посчитана: нет ставки"
		}
		seen := "в окне графика хаб видит"
		if d.facts {
			seen = "по его сменам хаб видит"
		}
		f.add("unentered", true, "не занесено %s (%s): %s %s на %s, %s — в таблице пусто", ddmm(d.date), d.model, seen,
			money.Micros(d.net).Cents(), strings.Join(d.pages, ", "), share)
	}
	for _, m := range models {
		f.add("unentered_unknown", false, "не занесено? %s: %s — хаб не доказал: %s", m, strings.Join(unknown[m], ", "), reason[m])
	}
	for _, p := range pending {
		f.add("facts_pending", true, "начисление из фактов неизвестно, не ноль — %s", p)
	}
	for _, p := range reportPending {
		f.add("reports_pending", true, "начисление по отчёту неизвестно, не ноль: день стоит как проведён — %s", p)
	}
	for _, p := range noReport {
		f.add("no_report", true, "смена без отчёта, день не начислен — %s", p)
	}
	return nil
}

// unresolvedFlags: salary rows of the journal no person was found for. One in this person's name may be a
// payout to them the debt does not know of yet.
func unresolvedFlags(ctx context.Context, q ledger.Querier, from string, res *Resolver, card Person, f *flagger) error {
	docs, err := ledger.PaidDocuments(ctx, q, "expense", salaryRow, from)
	if err != nil {
		return err
	}
	_, bad := payoutsOf(docs, from, res)
	names := map[string]bool{strings.ToLower(card.Name): true, strings.ToLower(parenthetical.ReplaceAllString(card.Name, "")): true}
	for _, a := range card.Aliases {
		names[strings.ToLower(a)] = true
	}
	others := 0
	for _, u := range bad {
		if names[strings.ToLower(strings.TrimSpace(u.Name))] {
			f.add("unresolved", true, "строка журнала #%d от %s на %s не разнесена: %s — долг может быть завышен", u.Num, ddmm(u.Date), u.Amount, u.Reason)
		} else {
			others++
		}
	}
	if others > 0 {
		f.add("unresolved", false, "ещё строк «Чаттер зарплата» не разнесено ни на кого: %d (ledger payables) — если среди них выплата этому человеку, долг завышен", others)
	}
	return nil
}

// shortSource names a source after the sheets in a comparison: «факты», «отчёт».
func shortSource(source string) string {
	if source == SourceReports {
		return "отчёт"
	}
	return "факты"
}

func orNever(s *string) string {
	if s == nil {
		return "никогда"
	}
	return *s
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func addDays(date string, n int) string {
	t, err := time.Parse(ts.DateLayout, date)
	if err != nil {
		return date
	}
	return t.AddDate(0, 0, n).Format(ts.DateLayout)
}

// ddmm prints a date as «07.09».
func ddmm(date string) string {
	if len(date) != 10 {
		return date
	}
	return date[8:10] + "." + date[5:7]
}

// span prints days as «07–13.09», «28.09–04.10» or «07.09».
func span(from, to string) string {
	switch {
	case from == to:
		return ddmm(from)
	case len(from) == 10 && len(to) == 10 && from[:7] == to[:7]:
		return from[8:10] + "–" + ddmm(to)
	}
	return ddmm(from) + "–" + ddmm(to)
}

// cellNum prints a sheet value exactly: «120», «123.45», «0.125».
func cellNum(m int64) string {
	if m%money.Scale == 0 {
		return strconv.FormatInt(m/money.Scale, 10)
	}
	return money.Micros(m).String()
}

// amt prints whole cents: «105», «197.50».
func amt(m int64) string {
	if m%money.Scale == 0 {
		return strconv.FormatInt(m/money.Scale, 10)
	}
	return money.Micros(m).Cents()
}

func signedAmt(m int64) string {
	if m < 0 {
		return "-" + amt(-m)
	}
	return "+" + amt(m)
}

func signedCents(m int64) string {
	if m > 0 {
		return "+" + money.Micros(m).Cents()
	}
	return money.Micros(m).Cents()
}
