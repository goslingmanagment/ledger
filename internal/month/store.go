package month

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/goslingmanagment/ledger/internal/hub"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
	"github.com/goslingmanagment/ledger/internal/payroll"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// LoadTabs reads current payroll. Sheet errors block only months that use sheets.
func LoadTabs(ctx context.Context, q ledger.Querier) ([]Tab, string, error) {
	return LoadTabsAsOf(ctx, q, "")
}

// LoadTabsAsOf reads the payroll postings known at docsAsOf, or the live books for "".
// Sheet cells have no recording history. OverlayPayroll restores those from a close.
func LoadTabsAsOf(ctx context.Context, q ledger.Querier, docsAsOf string) ([]Tab, string, error) {
	from, source, err := payroll.AfterFrom(ctx, q)
	if err != nil {
		return nil, "", err
	}
	set, err := hub.LoadSettings(ctx, q)
	if err != nil {
		return nil, "", err
	}
	models, _ := set.List("models") // A payroll-only database may have no card settings.
	return loadTabs(ctx, q, models, from, source, docsAsOf)
}

type tabKey struct{ model, name, person string }
type tabDay struct {
	index int
	date  string
}

// Index the slice by position until all days are assigned. A tab name can change hands.
type tabBook struct {
	tabs       []Tab
	sheetIdx   map[string]int
	ledgerIdx  map[tabKey]int
	workedSeen map[tabDay]bool
}

func (b *tabBook) worked(i int, date string) {
	k := tabDay{i, date}
	if !b.workedSeen[k] {
		b.tabs[i].Worked = append(b.tabs[i].Worked, date)
		b.workedSeen[k] = true
	}
}

func loadTabs(ctx context.Context, q ledger.Querier, models []string, afterFrom, afterSource, docsAsOf string) ([]Tab, string, error) {
	b := tabBook{sheetIdx: map[string]int{}, ledgerIdx: map[tabKey]int{}, workedSeen: map[tabDay]bool{}}
	errs, err := b.readSheets(ctx, q, afterFrom)
	if err != nil {
		return nil, "", err
	}
	if afterFrom != "" {
		cfg := Config{Models: models, AfterFrom: afterFrom, AfterSource: afterSource}
		sheets := len(b.tabs)
		if err := b.readAccruals(ctx, q, cfg, docsAsOf); err != nil {
			return nil, "", err
		}
		if docsAsOf == "" {
			if err := b.readZeroDays(ctx, q, cfg); err != nil {
				return nil, "", err
			}
		}
		ledgerTabs := b.tabs[sheets:]
		sort.Slice(ledgerTabs, func(i, j int) bool {
			a, z := ledgerTabs[i], ledgerTabs[j]
			if a.Model != z.Model {
				return a.Model < z.Model
			}
			if a.Name != z.Name {
				return a.Name < z.Name
			}
			return a.Person < z.Person
		})
		for i := range b.tabs {
			sort.Strings(b.tabs[i].Worked)
		}
	}
	return b.tabs, strings.Join(errs, "; "), nil
}

func (b *tabBook) readSheets(ctx context.Context, q ledger.Querier, afterFrom string) ([]string, error) {
	var errs []string
	var read int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM payroll_tables`).Scan(&read); err != nil {
		return nil, err
	}
	if read == 0 {
		return []string{"таблицы выплат ещё не собраны"}, nil
	}
	failed, err := q.QueryContext(ctx, `SELECT model, COALESCE(error, '') FROM payroll_tables WHERE status <> 'ok' ORDER BY model`)
	if err != nil {
		return nil, err
	}
	for failed.Next() {
		var model, tableErr string
		if err := failed.Scan(&model, &tableErr); err != nil {
			failed.Close()
			return nil, err
		}
		errs = append(errs, "таблица "+model+": "+tableErr)
	}
	failed.Close()
	if err := failed.Err(); err != nil {
		return nil, err
	}
	// A tab gone from the sheet's lists is not read by the card, as in the script; its debts stay in payroll.
	rows, err := q.QueryContext(ctx, `SELECT model, name, COALESCE(person, ''), status, COALESCE(error, ''), COALESCE(notes, '[]') FROM payroll_tabs WHERE listed = 1 ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var model, name, person, status, tabErr, notes string
		if err := rows.Scan(&model, &name, &person, &status, &tabErr, &notes); err != nil {
			rows.Close()
			return nil, err
		}
		if status != "ok" {
			errs = append(errs, model+"/"+name+": "+tabErr)
			continue
		}
		t := Tab{Model: model, Name: name, Person: person, Days: map[string]float64{}}
		_ = json.Unmarshal([]byte(notes), &t.Notes)
		b.sheetIdx[model+"\x00"+name] = len(b.tabs)
		b.tabs = append(b.tabs, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	query := `SELECT model, name, date, amount, worked FROM payroll_days`
	var args []any
	if afterFrom != "" {
		query += ` WHERE date < ?`
		args = append(args, afterFrom)
	}
	drows, err := q.QueryContext(ctx, query+` ORDER BY date`, args...)
	if err != nil {
		return nil, err
	}
	defer drows.Close()
	for drows.Next() {
		var model, name, date string
		var amount float64
		var worked int
		if err := drows.Scan(&model, &name, &date, &amount, &worked); err != nil {
			return nil, err
		}
		i, ok := b.sheetIdx[model+"\x00"+name]
		if !ok {
			continue
		}
		if amount != 0 {
			b.tabs[i].Days[date] = amount
		}
		if worked != 0 {
			b.worked(i, date)
		}
	}
	return errs, drows.Err()
}

func (b *tabBook) findTab(k tabKey) (int, bool) {
	if i, ok := b.sheetIdx[k.model+"\x00"+k.name]; ok && (b.tabs[i].Person == "" || b.tabs[i].Person == k.person) {
		b.tabs[i].Person = k.person
		return i, true
	}
	i, ok := b.ledgerIdx[k]
	return i, ok
}

func (b *tabBook) accrualTab(k tabKey) int {
	if i, ok := b.findTab(k); ok {
		return i
	}
	i := len(b.tabs)
	b.ledgerIdx[k] = i
	b.tabs = append(b.tabs, Tab{Model: k.model, Name: k.name, Person: k.person, Days: map[string]float64{}, ledgerOnly: true})
	return i
}

func (b *tabBook) readAccruals(ctx context.Context, q ledger.Querier, cfg Config, cut string) error {
	// Only the payable side of accruals. Salary expense lines also carry documents and clawbacks.
	rows, err := q.QueryContext(ctx, `SELECT e.id, e.source_key, substr(e.effective_at, 1, 10), l.account, l.amount
		FROM entries e JOIN lines l ON l.entry_id = e.id AND l.account LIKE 'payable:%'
		WHERE e.kind = ? AND substr(e.effective_at, 1, 10) >= ?
		  AND (? = '' OR e.recorded_at <= ?)
		  AND NOT EXISTS (SELECT 1 FROM entries r WHERE r.reverses_id = e.id AND (? = '' OR r.recorded_at <= ?))
		ORDER BY substr(e.effective_at, 1, 10), e.id`, payroll.KindAccrual, cfg.AfterFrom, cut, cut, cut, cut)
	if err != nil {
		return err
	}
	defer rows.Close()
	sums := map[tabDay]int64{}
	for rows.Next() {
		var id, amount int64
		var key, date, account string
		if err := rows.Scan(&id, &key, &date, &account, &amount); err != nil {
			return err
		}
		day, _, _, parsed := payroll.ParseAccrualKey(key)
		model, name, keyDate, ok := payroll.SplitDayKey(day)
		_, dateErr := time.Parse(ts.DateLayout, keyDate)
		if !parsed || !ok || dateErr != nil || model == "" || name == "" {
			return fmt.Errorf("начисление #%d: неверный source_key", id)
		}
		i := b.accrualTab(tabKey{cfg.CanonicalModel(model), name, strings.TrimPrefix(account, "payable:")})
		sums[tabDay{i, date}] -= amount
		b.worked(i, date)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for day, amount := range sums {
		days := b.tabs[day.index].Days
		if amount == 0 {
			delete(days, day.date)
		} else {
			days[day.date] = money.Micros(amount).Float()
		}
	}
	return nil
}

// A priced zero has no entry. Only the live projections can attest to these shifts.
func (b *tabBook) readZeroDays(ctx context.Context, q ledger.Querier, cfg Config) error {
	var query string
	switch cfg.AfterSource {
	case payroll.SourceReports:
		query = `SELECT person, COALESCE(NULLIF(tab_model, ''), model), COALESCE(tab_name, ''), day
			FROM report_accruals WHERE day >= ? AND amount_micros = 0 ORDER BY day, person, model`
	case payroll.SourceFacts:
		query = `SELECT person, model, '', day FROM fact_accruals
			WHERE day >= ? AND person IS NOT NULL GROUP BY person, model, day
			HAVING COUNT(*) = COUNT(amount_micros) AND SUM(amount_micros) = 0 ORDER BY day, person, model`
	default:
		return nil
	}
	rows, err := q.QueryContext(ctx, query, cfg.AfterFrom)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var person, model, name, day string
		if err := rows.Scan(&person, &model, &name, &day); err != nil {
			return err
		}
		model = cfg.CanonicalModel(model)
		i, found := b.findTab(tabKey{model, name, person})
		if !found {
			for j, t := range b.tabs {
				if t.Model == model && t.Person == person {
					i, found = j, true
					break
				}
			}
		}
		if !found {
			i = b.accrualTab(tabKey{model, payroll.RegistryTabName(person), person})
		}
		b.worked(i, day)
	}
	return rows.Err()
}

// RefreshCards recomputes the cards of every month from the first full one to the current one.
func RefreshCards(ctx context.Context, tx *sql.Tx, asOf, now time.Time) error {
	cfg, err := LoadConfig(ctx, tx)
	if err != nil {
		return err
	}
	rows, err := JournalRows(ctx, tx, "")
	if err != nil {
		return err
	}
	tabs, tabsErr, err := loadTabs(ctx, tx, cfg.Models, cfg.AfterFrom, cfg.AfterSource, "")
	if err != nil {
		return err
	}
	// Workboard sees the reason. Keep the underlying rows and payroll details on the full card only.
	const unavailable = "карточка месяца не посчитана — подробности в ledger month show"
	save := func(month, status, reason string, card any) error {
		raw, err := json.Marshal(card)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO month_cards(month, as_of, computed_at, status, reason, card) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(month) DO UPDATE SET as_of = excluded.as_of, computed_at = excluded.computed_at, status = excluded.status,
			reason = excluded.reason, card = excluded.card`, month, ts.Format(asOf), ts.Format(now), status, reason, string(raw))
		return err
	}
	var months []string
	for m := cfg.FullLedger; !m.After(asOf); m = m.AddDate(0, 1, 0) {
		months = append(months, ts.Month(m))
	}
	src := DBSource{Ctx: ctx, Q: tx}
	cv, err := BuildCover(cfg, src, rows, asOf)
	if err != nil {
		var f Fail
		if !hub.IsRefusal(err) && !errors.As(err, &f) {
			return err
		}
		for _, m := range months {
			if serr := save(m, "unknown", unavailable, map[string]any{}); serr != nil {
				return serr
			}
		}
		return nil
	}
	if tabs == nil {
		tabs = []Tab{}
	}
	for _, m := range months {
		card, err := BuildCard(cv, m, tabs)
		if err != nil {
			var f Fail
			if !hub.IsRefusal(err) && !errors.As(err, &f) {
				return err
			}
			if serr := save(m, "unknown", unavailable, map[string]any{}); serr != nil {
				return serr
			}
			continue
		}
		snap := card.Snapshot()
		snap["checks"] = card.Checks(tabsErr)
		snap["notes"] = card.Notes
		reason := ""
		if cfg.UsesSheets(m) && tabsErr != "" {
			reason = "таблицы выплат не проверены"
		}
		if err := save(m, "ok", reason, snap); err != nil {
			return err
		}
	}
	return nil
}

// PayrollOf renders the tabs' days of a month the way the closing snapshot keeps them.
func PayrollOf(tabs []Tab, month string) map[string]map[string]float64 {
	out := map[string]map[string]float64{}
	for _, t := range tabs {
		key := t.Model + "/" + t.Name
		days := out[key]
		if days == nil {
			days = map[string]float64{}
		}
		for d, v := range t.Days {
			if d[:7] == month {
				days[d] += v
			}
		}
		if !t.ledgerOnly || len(days) != 0 {
			out[key] = days
		}
	}
	return out
}
