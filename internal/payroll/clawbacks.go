package payroll

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/goslingmanagment/ledger/internal/auth"
	"github.com/goslingmanagment/ledger/internal/hub"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
	"github.com/goslingmanagment/ledger/internal/server"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// Posting kinds for chargeback clawbacks and post-payout restores.
const (
	KindClawback        = "clawback:payroll"
	KindClawbackRestore = "clawback:restore"
)

func init() {
	server.Register(func(s *server.Server) {
		s.Mux.Handle("GET /v1/payouts/clawback-quote", auth.RequireAny(s, []string{auth.ScopePayouts, auth.ScopeRead}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawItems := r.URL.Query()["item"]
			if len(rawItems) == 0 || len(rawItems) > 50 {
				server.WriteError(w, http.StatusBadRequest, "item: нужно от 1 до 50 целей вида tx|person|date|modelSlug|baseMills")
				return
			}
			reqs := make([]ClawbackQuoteRequest, 0, len(rawItems))
			for _, raw := range rawItems {
				req, err := parseQuoteItem(raw)
				if err != nil {
					server.WriteError(w, http.StatusBadRequest, err.Error())
					return
				}
				reqs = append(reqs, req)
			}
			ans, err := QuoteClawbacks(r.Context(), s.Store.RO, reqs)
			if err != nil {
				s.Log.Error("clawback quote", "key", auth.KeyName(r.Context()), "err", err)
				server.WriteError(w, http.StatusInternalServerError, "расчёт вычета не прочитан: сбой сервиса, подробности в журнале")
				return
			}
			server.WriteJSON(w, http.StatusOK, ans)
		})))
	})
}

// clawbackKey builds the deterministic source_key: "<kind>:<model>/<slug>:<reportDate>#<clawbackID>.<n>".
func clawbackKey(kind, model, slug, reportDate string, clawbackID int64, n int) string {
	return fmt.Sprintf("%s:%s/%s:%s#%d.%d", kind, model, slug, reportDate, clawbackID, n)
}

// parseClawbackKey parses a clawback:payroll or clawback:restore source_key.
func parseClawbackKey(key string) (kind, model, slug, reportDate string, clawbackID int64, n int, ok bool) {
	switch {
	case strings.HasPrefix(key, KindClawback+":"):
		kind = KindClawback
		key = strings.TrimPrefix(key, KindClawback+":")
	case strings.HasPrefix(key, KindClawbackRestore+":"):
		kind = KindClawbackRestore
		key = strings.TrimPrefix(key, KindClawbackRestore+":")
	default:
		return "", "", "", "", 0, 0, false
	}
	hash := strings.LastIndexByte(key, '#')
	if hash < 0 {
		return "", "", "", "", 0, 0, false
	}
	left, right := key[:hash], key[hash+1:]
	dot := strings.LastIndexByte(right, '.')
	if dot <= 0 {
		return "", "", "", "", 0, 0, false
	}
	idVal, err1 := strconv.ParseInt(right[:dot], 10, 64)
	nVal, err2 := strconv.Atoi(right[dot+1:])
	if err1 != nil || err2 != nil || idVal <= 0 || nVal <= 0 {
		return "", "", "", "", 0, 0, false
	}
	if len(left) < 12 || left[len(left)-11] != ':' {
		return "", "", "", "", 0, 0, false
	}
	reportDate = left[len(left)-10:]
	model, slug, hasSlash := strings.Cut(left[:len(left)-11], "/")
	if !hasSlash || model == "" || slug == "" {
		return "", "", "", "", 0, 0, false
	}
	return kind, model, slug, reportDate, idVal, nVal, true
}

func resolveModelName(ctx context.Context, q ledger.Querier, modelSlug string) (string, error) {
	var name string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(
		(SELECT j.value FROM settings s, json_each(s.value) j WHERE s.key = 'hub_model_slugs' AND json_valid(s.value) AND j.key = ? COLLATE NOCASE),
		(SELECT t.model FROM payroll_tabs t WHERE t.model = ? COLLATE NOCASE LIMIT 1),
		(SELECT t.model_slug FROM hub_pay_terms t WHERE t.model_slug = ? COLLATE NOCASE LIMIT 1),
		?
	)`, modelSlug, modelSlug, modelSlug, modelSlug).Scan(&name)
	return name, err
}

func loadDepartedPeople(ctx context.Context, q ledger.Querier) (map[string]bool, error) {
	out := map[string]bool{}
	rows, err := q.QueryContext(ctx, `SELECT slug FROM people WHERE status = 'departed'
		UNION SELECT code FROM hub_people WHERE state = 'left'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, err
		}
		out[slug] = true
	}
	return out, rows.Err()
}

type bookedSaleSlice struct {
	tabModel   string
	day        string
	baseMicros int64
	rate       float64
	terms      dayTerms
}

// lookupBookedSale reads the actually booked counted base for (person, transactionID, tabModel)
// from v_booked_report_days + hub_shift_report_lines.
func lookupBookedSale(ctx context.Context, q ledger.Querier, person string, txID int64, tabModel string, termsFrom string, hubTerms HubTerms) ([]bookedSaleSlice, error) {
	txRef := strconv.FormatInt(txID, 10)
	rows, err := q.QueryContext(ctx, `SELECT b.tab, b.day, b.rate, SUM(l.amount_micros)
		FROM v_booked_report_days b
		JOIN json_each(b.hub_reports) jr
		JOIN hub_shift_report_lines l
		  ON l.report_id = CAST(jr.value AS INTEGER)
		 AND l.transaction_ref = ?
		 AND l.counted = 1
		 AND l.disputed = 0
		WHERE b.person = ?
		  AND lower(substr(b.tab, 1, instr(b.tab, '/') - 1)) = lower(?)
		GROUP BY b.entry_id, b.tab, b.day, b.rate
		ORDER BY b.day, b.entry_id`, txRef, person, tabModel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bookedSaleSlice
	for rows.Next() {
		var tab, day string
		var rate sql.NullFloat64
		var base int64
		if err := rows.Scan(&tab, &day, &rate, &base); err != nil {
			return nil, err
		}
		if base <= 0 || !rate.Valid {
			continue
		}
		model, _, _ := strings.Cut(tab, "/")
		r := rate.Float64
		dt := dayTerms{rate: &r}
		if termsFrom != "" && day >= termsFrom {
			if h := hubTerms.On(person, model, day); h != nil {
				hr := h.Rate()
				if hr == r || (hr-r > -1e-9 && hr-r < 1e-9) {
					bp := h.ShareBP
					dt.shareBP = &bp
				}
			}
		}
		out = append(out, bookedSaleSlice{tabModel: model, day: day, baseMicros: base, rate: r, terms: dt})
	}
	return out, rows.Err()
}

func hasCurrentHubReportSale(ctx context.Context, q ledger.Querier, person string, txID int64) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*)
		FROM hub_shift_reports r
		JOIN hub_shift_report_lines l ON l.report_id = r.id
		WHERE r.person = ? AND r.current = 1 AND r.problem IS NULL
		  AND l.transaction_ref = ? AND l.counted = 1 AND l.disputed = 0`,
		person, strconv.FormatInt(txID, 10)).Scan(&n)
	return n > 0, err
}

// hasCleanCurrentHubReport says whether the mirror holds a current, stored (problem-free) Hub report of the person's day.
func hasCleanCurrentHubReport(ctx context.Context, q ledger.Querier, person, reportDate string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM hub_shift_reports
		WHERE person = ? AND report_date = ? AND current = 1 AND problem IS NULL`, person, reportDate).Scan(&n)
	return n > 0, err
}

func latestPendingChangeState(ctx context.Context, q ledger.Querier, person, tabModel, day string) (string, error) {
	var state string
	err := q.QueryRowContext(ctx, `SELECT state FROM payroll_pending_changes
		WHERE person = ? AND lower(model) = lower(?) AND date = ?
		ORDER BY id DESC LIMIT 1`, person, tabModel, day).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return state, err
}

func priceClawback(baseMills int64, slices []bookedSaleSlice) (wantMicros, appliedBaseMicros int64, tabModel string, rate float64) {
	left := baseMills * 1000
	for _, sl := range slices {
		if left <= 0 {
			break
		}
		part := min(left, sl.baseMicros)
		wantMicros += sl.terms.share(part)
		appliedBaseMicros += part
		left -= part
		if tabModel == "" {
			tabModel = sl.tabModel
			rate = sl.rate
		}
	}
	return wantMicros, appliedBaseMicros, tabModel, rate
}

type hubClawbackRow struct {
	id               int64
	reversalID       int64
	transactionID    int64
	pageLabel        string
	modelSlug        string
	person           string
	reportDate       string
	baseMills        int64
	countedBaseMills int64
	state            string
	capMicros        sql.NullInt64
	tabModel         string
}

type activeClawbackEntry struct {
	id         int64
	kind       string
	clawbackID int64
	tabModel   string
	reportDate string
	n          int
	// signedDeduction is positive for clawback:payroll (reduces debt), negative for clawback:restore (restores debt).
	signedDeduction int64
	settled         bool
}

// reconcileClawbacks posts, reverses, or restores clawback entries so the ledger matches hub_clawbacks
// against booked report versions and cumulative departed caps. Runs inside Rebuild() before final rebuildFIFO.
func reconcileClawbacks(ctx context.Context, tx *sql.Tx, now time.Time, rep *Report) error {
	// Fast path: skip if there are neither mirrored clawbacks nor active clawback postings.
	var hasRows int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM hub_clawbacks WHERE target = 'person')
		+ (SELECT COUNT(*) FROM entries WHERE kind IN (?, ?) AND reverses_id IS NULL
		   AND NOT EXISTS (SELECT 1 FROM entries r WHERE r.reverses_id = entries.id))`,
		KindClawback, KindClawbackRestore).Scan(&hasRows); err != nil {
		return err
	}
	if hasRows == 0 {
		return markClawbacksApplied(ctx, tx, now)
	}

	fifoState, err := computeFIFO(ctx, tx)
	if err != nil {
		return err
	}
	departed, err := loadDepartedPeople(ctx, tx)
	if err != nil {
		return err
	}
	termsFrom, err := TermsHubFrom(ctx, tx)
	if err != nil {
		return err
	}
	var hubTerms HubTerms
	if termsFrom != "" {
		if hubTerms, err = LoadHubTerms(ctx, tx); err != nil {
			return err
		}
	}

	// Read all clawback entries (including reversed ones for max counter n, active ones for kept/loose).
	erows, err := tx.QueryContext(ctx, `SELECT e.id, e.kind, COALESCE(e.source_key, ''), l.amount,
		NOT EXISTS (SELECT 1 FROM entries r WHERE r.reverses_id = e.id) AS active
		FROM entries e
		JOIN lines l ON l.entry_id = e.id AND l.account LIKE 'payable:%'
		WHERE e.kind IN (?, ?) AND e.reverses_id IS NULL
		ORDER BY e.id`, KindClawback, KindClawbackRestore)
	if err != nil {
		return err
	}
	maxN := map[int64]int{}
	activeByClawback := map[int64][]activeClawbackEntry{}
	for erows.Next() {
		var id, amt int64
		var kind, key string
		var active bool
		if err := erows.Scan(&id, &kind, &key, &amt, &active); err != nil {
			erows.Close()
			return err
		}
		_, model, _, reportDate, cid, n, ok := parseClawbackKey(key)
		if !ok {
			erows.Close()
			return fmt.Errorf("проводка вычета %d: непонятный source_key %q", id, key)
		}
		if n > maxN[cid] {
			maxN[cid] = n
		}
		if !active {
			continue
		}
		// On payable:<slug>: clawback:payroll is Dr (+amt), clawback:restore is Cr (-amt).
		activeByClawback[cid] = append(activeByClawback[cid], activeClawbackEntry{
			id:              id,
			kind:            kind,
			clawbackID:      cid,
			tabModel:        model,
			reportDate:      reportDate,
			n:               n,
			signedDeduction: amt,
			settled:         fifoState.settledEntries[id],
		})
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return err
	}

	// Read all person clawbacks grouped by person in deterministic id ASC order.
	rows, err := tx.QueryContext(ctx, `SELECT id, reversal_id, transaction_id, page_label, model_slug, person, report_date,
		base_mills, counted_base_mills, state, cap_micros, tab_model
		FROM hub_clawbacks WHERE target = 'person' ORDER BY person, id`)
	if err != nil {
		return err
	}
	byPerson := map[string][]hubClawbackRow{}
	var peopleOrder []string
	for rows.Next() {
		var r hubClawbackRow
		if err := rows.Scan(&r.id, &r.reversalID, &r.transactionID, &r.pageLabel, &r.modelSlug, &r.person, &r.reportDate,
			&r.baseMills, &r.countedBaseMills, &r.state, &r.capMicros, &r.tabModel); err != nil {
			rows.Close()
			return err
		}
		if _, ok := byPerson[r.person]; !ok {
			peopleOrder = append(peopleOrder, r.person)
		}
		byPerson[r.person] = append(byPerson[r.person], r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	today := ts.Date(now)
	nowStr := ts.Format(now)
	for _, person := range peopleOrder {
		isDeparted := departed[person]
		avail := int64(0)
		if isDeparted {
			avail = max(int64(0), fifoState.balanceWithoutLoose[person])
		}
		for _, x := range byPerson[person] {
			entries := activeByClawback[x.id]
			var kept, looseNet int64
			var looseEntries []activeClawbackEntry
			for _, ae := range entries {
				if ae.settled {
					kept += ae.signedDeduction
				} else {
					looseNet += ae.signedDeduction
					looseEntries = append(looseEntries, ae)
				}
			}

			tabModel, err := resolveModelName(ctx, tx, x.modelSlug)
			if err != nil {
				return err
			}

			var rawWant, appliedBase int64
			var rate float64
			problem := ""
			skipPost := false
			if x.state == "active" && x.baseMills > 0 {
				slices, err := lookupBookedSale(ctx, tx, x.person, x.transactionID, tabModel, termsFrom, hubTerms)
				if err != nil {
					return err
				}
				if len(slices) == 0 {
					inCurrent, err := hasCurrentHubReportSale(ctx, tx, x.person, x.transactionID)
					if err != nil {
						return err
					}
					if inCurrent {
						pcState, err := latestPendingChangeState(ctx, tx, x.person, tabModel, x.reportDate)
						if err != nil {
							return err
						}
						if pcState == stateDismissed {
							problem = "change_dismissed"
						} else {
							problem = "not_booked_yet"
							skipPost = true
						}
					} else {
						// Neither booked nor in the mirror's current version: either the version with the sale has not
						// arrived (held by Hub, stored with a problem, not read yet) and the deduction waits, or a clean
						// current report of that day really left the sale out and nothing is deducted.
						clean, err := hasCleanCurrentHubReport(ctx, tx, x.person, x.reportDate)
						if err != nil {
							return err
						}
						if !clean {
							problem = "not_booked_yet"
							skipPost = true
						}
					}
				} else {
					rawWant, appliedBase, tabModel, rate = priceClawback(x.baseMills, slices)
				}
			}
			if tabModel == "" {
				tabModel = x.tabModel
			}
			if tabModel == "" && len(entries) > 0 {
				tabModel = entries[0].tabModel
			}

			if skipPost {
				if _, err := tx.ExecContext(ctx, `UPDATE hub_clawbacks SET tab_model = ?, problem = ?, updated_at = ? WHERE id = ?`,
					tabModel, problem, nowStr, x.id); err != nil {
					return err
				}
				continue
			}

			want := rawWant
			waived := int64(0)
			capOut := x.capMicros
			if isDeparted && rawWant > 0 {
				needLoose := max(int64(0), rawWant-kept)
				rowCap := avail
				if capOut.Valid && capOut.Int64 < rowCap {
					rowCap = capOut.Int64
				}
				if !capOut.Valid {
					capOut = sql.NullInt64{Int64: rowCap, Valid: true}
				}
				if rawWant >= kept {
					looseWant := min(needLoose, rowCap)
					want = kept + looseWant
					avail = max(int64(0), avail-looseWant)
				} else {
					want = rawWant
				}
				waived = max(int64(0), rawWant-want)
			}

			if want != kept+looseNet {
				for _, le := range looseEntries {
					if _, err := ledger.Reverse(ctx, tx, le.id, ledger.Reversal{
						Author:      author,
						EffectiveAt: today,
						Memo:        fmt.Sprintf("сторно вычета: чарджбэк #%d пересчитан", x.reversalID),
					}, now); err != nil {
						return err
					}
					rep.Reversals++
				}
				rest := want - kept
				if rest != 0 {
					maxN[x.id]++
					n := maxN[x.id]
					var kind, memo string
					var lines []ledger.Line
					if rest > 0 {
						kind = KindClawback
						memo = fmt.Sprintf("вычет: чарджбэк #%d за %s (%s)", x.reversalID, ddmm(x.reportDate), x.pageLabel)
						lines = []ledger.Line{
							{Account: "payable:" + x.person, Amount: money.Micros(rest)},
							{Account: salary, Amount: money.Micros(-rest), Memo: tabModel},
						}
					} else {
						kind = KindClawbackRestore
						memo = fmt.Sprintf("возврат вычета: чарджбэк #%d за %s (%s)", x.reversalID, ddmm(x.reportDate), x.pageLabel)
						lines = []ledger.Line{
							{Account: "payable:" + x.person, Amount: money.Micros(rest)},
							{Account: salary, Amount: money.Micros(-rest), Memo: tabModel},
						}
					}
					key := clawbackKey(kind, tabModel, x.person, x.reportDate, x.id, n)
					if _, err := ledger.Post(ctx, tx, ledger.Entry{
						EffectiveAt: today,
						Kind:        kind,
						Memo:        memo,
						Author:      author,
						SourceKey:   key,
						Lines:       lines,
					}, now); err != nil {
						return fmt.Errorf("clawback %d: %w", x.id, err)
					}
					rep.Accruals++
				}
			}
			// A restore gives a departed person's balance back, posted now or still unsettled from an earlier pass
			// (balanceWithoutLoose leaves loose postings out): a later row (Hub re-deciding a base cancels the old row
			// and inserts a new one) may deduct from it again, in this pass and in every next one.
			if isDeparted && want < kept {
				avail += kept - want
			}

			if _, err := tx.ExecContext(ctx, `UPDATE hub_clawbacks
				SET tab_model = ?, rate = ?, applied_base_micros = ?, cap_micros = ?, waived_micros = ?, want_micros = ?, problem = ?, updated_at = ?
				WHERE id = ?`,
				tabModel, rate, appliedBase, capOut, waived, want, problem, nowStr, x.id); err != nil {
				return err
			}
		}
	}
	return markClawbacksApplied(ctx, tx, now)
}

func markClawbacksApplied(ctx context.Context, tx *sql.Tx, now time.Time) error {
	st, err := hub.ReadClawbacksStatus(ctx, tx)
	if err != nil {
		return err
	}
	if st.State == "ok" && st.AppliedRev != st.Rev {
		st.AppliedRev = st.Rev
		return hub.WriteClawbacksStatus(ctx, tx, st, now)
	}
	return nil
}

// openClawbackNetByPerson returns SUM(unpaid) from payable_clawbacks per person (< 0 for open deductions, > 0 for open restores).
func openClawbackNetByPerson(ctx context.Context, q ledger.Querier) (map[string]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT person, COALESCE(SUM(unpaid), 0) FROM payable_clawbacks WHERE unpaid <> 0 GROUP BY person`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var person string
		var sum int64
		if err := rows.Scan(&person, &sum); err != nil {
			return nil, err
		}
		out[person] = sum
	}
	return out, rows.Err()
}

func openClawbackNetOf(ctx context.Context, q ledger.Querier, slug string) (int64, error) {
	var sum int64
	err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(unpaid), 0) FROM payable_clawbacks WHERE person = ? AND unpaid <> 0`, slug).Scan(&sum)
	return sum, err
}

// ---- Read-only clawback quote (GET /v1/payouts/clawback-quote) ----

// ClawbackQuoteRequest is one target requested by Hub for preview before deciding.
type ClawbackQuoteRequest struct {
	TransactionID int64
	Person        string
	ReportDate    string
	ModelSlug     string
	BaseMills     int64
}

// ClawbackQuoteItem is Ledger's read-only preview for one target.
type ClawbackQuoteItem struct {
	TransactionID    int64   `json:"transactionId"`
	Person           string  `json:"person"`
	ReportDate       string  `json:"reportDate"`
	ModelSlug        string  `json:"modelSlug"`
	BaseMills        int64   `json:"baseMills"`
	BookedBaseMicros int64   `json:"bookedBaseMicros"`
	Rate             float64 `json:"rate"`
	TabModel         string  `json:"tabModel"`
	WantMicros       int64   `json:"wantMicros"`
	DayPaid          bool    `json:"dayPaid"`
	PaidByDocs       []int   `json:"paidByDocs"`
	Departed         bool    `json:"departed"`
	BalanceMicros    int64   `json:"balanceMicros"`
	CapMicros        *int64  `json:"capMicros"`
}

// ClawbackQuoteAnswer is the reply of GET /v1/payouts/clawback-quote.
type ClawbackQuoteAnswer struct {
	OK    bool                `json:"ok"`
	Items []ClawbackQuoteItem `json:"items"`
}

func parseQuoteItem(raw string) (ClawbackQuoteRequest, error) {
	parts := strings.Split(raw, "|")
	if len(parts) != 5 {
		return ClawbackQuoteRequest{}, fmt.Errorf("item %q: нужен формат tx|person|date|modelSlug|baseMills", raw)
	}
	txID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || txID <= 0 {
		return ClawbackQuoteRequest{}, fmt.Errorf("item %q: неверный transactionId", raw)
	}
	if !slugRe.MatchString(parts[1]) {
		return ClawbackQuoteRequest{}, fmt.Errorf("item %q: неверный код человека %q", raw, parts[1])
	}
	if _, err := time.Parse(ts.DateLayout, parts[2]); err != nil {
		return ClawbackQuoteRequest{}, fmt.Errorf("item %q: неверная дата %q", raw, parts[2])
	}
	if strings.TrimSpace(parts[3]) == "" {
		return ClawbackQuoteRequest{}, fmt.Errorf("item %q: пустой modelSlug", raw)
	}
	baseMills, err := strconv.ParseInt(parts[4], 10, 64)
	if err != nil || baseMills < 0 {
		return ClawbackQuoteRequest{}, fmt.Errorf("item %q: неверная baseMills", raw)
	}
	return ClawbackQuoteRequest{
		TransactionID: txID,
		Person:        parts[1],
		ReportDate:    parts[2],
		ModelSlug:     parts[3],
		BaseMills:     baseMills,
	}, nil
}

// QuoteClawbacks prices a batch of candidate targets using the same booked-report and departed-cap logic as reconcileClawbacks.
func QuoteClawbacks(ctx context.Context, db *sql.DB, reqs []ClawbackQuoteRequest) (ClawbackQuoteAnswer, error) {
	ans := ClawbackQuoteAnswer{OK: true, Items: make([]ClawbackQuoteItem, 0, len(reqs))}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return ans, err
	}
	defer tx.Rollback()

	departed, err := loadDepartedPeople(ctx, tx)
	if err != nil {
		return ans, err
	}
	termsFrom, err := TermsHubFrom(ctx, tx)
	if err != nil {
		return ans, err
	}
	var hubTerms HubTerms
	if termsFrom != "" {
		if hubTerms, err = LoadHubTerms(ctx, tx); err != nil {
			return ans, err
		}
	}

	balances := map[string]int64{}
	availDeparted := map[string]int64{}
	loadBalance := func(person string) (int64, error) {
		if b, ok := balances[person]; ok {
			return b, nil
		}
		var b int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(balance_micros, 0) FROM v_payables WHERE person = ?`, person).Scan(&b)
		if errors.Is(err, sql.ErrNoRows) {
			b = 0
			err = nil
		}
		if err != nil {
			return 0, err
		}
		balances[person] = b
		if departed[person] {
			availDeparted[person] = max(int64(0), b)
		}
		return b, nil
	}

	for _, req := range reqs {
		tabModel, err := resolveModelName(ctx, tx, req.ModelSlug)
		if err != nil {
			return ans, err
		}
		slices, err := lookupBookedSale(ctx, tx, req.Person, req.TransactionID, tabModel, termsFrom, hubTerms)
		if err != nil {
			return ans, err
		}
		var rawWant, bookedBase int64
		var rate float64
		for _, sl := range slices {
			bookedBase += sl.baseMicros
		}
		rawWant, _, resolvedModel, rate := priceClawback(req.BaseMills, slices)
		if resolvedModel != "" {
			tabModel = resolvedModel
		}
		dayPaid, paidBy, err := bookedDayPaidState(ctx, tx, req.Person, tabModel, req.ReportDate)
		if err != nil {
			return ans, err
		}
		bal, err := loadBalance(req.Person)
		if err != nil {
			return ans, err
		}
		item := ClawbackQuoteItem{
			TransactionID:    req.TransactionID,
			Person:           req.Person,
			ReportDate:       req.ReportDate,
			ModelSlug:        req.ModelSlug,
			BaseMills:        req.BaseMills,
			BookedBaseMicros: bookedBase,
			Rate:             rate,
			TabModel:         tabModel,
			WantMicros:       rawWant,
			DayPaid:          dayPaid,
			PaidByDocs:       paidBy,
			Departed:         departed[req.Person],
			BalanceMicros:    bal,
		}
		if item.Departed {
			rem := availDeparted[req.Person]
			item.CapMicros = &rem
			if item.WantMicros > rem {
				item.WantMicros = rem
			}
			availDeparted[req.Person] = max(int64(0), rem-item.WantMicros)
		}
		ans.Items = append(ans.Items, item)
	}
	return ans, tx.Commit()
}

// bookedDayPaidState says whether the person's booked day is paid in full (less than paidUnder left) and by which
// payout documents.
func bookedDayPaidState(ctx context.Context, q ledger.Querier, person, tabModel, day string) (bool, []int, error) {
	rows, err := q.QueryContext(ctx, `SELECT paid, unpaid, paid_by FROM payable_days
		WHERE person = ? AND kind = 'day' AND lower(model) = lower(?) AND date = ?`, person, tabModel, day)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	var anyPaid bool
	var unpaidSum int64
	seen := map[int]bool{}
	docs := []int{}
	for rows.Next() {
		var p, u int64
		var by string
		if err := rows.Scan(&p, &u, &by); err != nil {
			return false, nil, err
		}
		anyPaid = anyPaid || p > 0
		unpaidSum += u
		var nums []int
		if json.Unmarshal([]byte(by), &nums) == nil {
			for _, n := range nums {
				if n > 0 && !seen[n] {
					seen[n] = true
					docs = append(docs, n)
				}
			}
		}
	}
	sort.Ints(docs)
	return anyPaid && unpaidSum < int64(paidUnder), docs, rows.Err()
}
