package payroll

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/hub"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
	"github.com/goslingmanagment/ledger/internal/server"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// The pay terms of the people registry (ecosystem H3): a person's share and fix per shift on a model live in Hub's
// people registry («Люди → карточка → График и условия»), each term valid from a day until the person's next term of the
// model. The job hub-terms reads Hub's feed (GET /api/v1/agent/people) every 15 minutes after a cursor by the people's
// updatedAt, with an overlap, using ledger's Hub key; the terms come only when the key has read:pay_terms
// (payTermsIncluded), and without it nothing is kept. Every person served is stored whole (hub_people) and so are their
// terms (hub_pay_terms): a term Hub no longer serves for a person it serves is marked gone, never deleted.
//
// Until settings.payroll_terms_hub_from the registry is a shadow: the tabs' headers price every day (Terms), and the
// registry only stands beside them in `ledger payroll terms diff` and the health check. From that day a day's accrual
// (the reports' and the facts') takes the person's term valid ON THAT DAY from the registry; a day with no registry term
// keeps the tab's header and the health check fails for that person. The tab still says where a day is posted.

// SettingTermsHubFrom is the first Moscow day whose accruals take the person's terms from the registry of Hub; empty or
// absent — the tabs' headers.
const SettingTermsHubFrom = "payroll_terms_hub_from"

// HubTermsJob is the scheduler's name of the job that reads the registry's feed.
const HubTermsJob = "hub-terms"

const (
	termsCursor       = "hub:people"
	termsStatusCursor = "hub:people:status"
	// termsOverlap is how far before the last updatedAt served the next read asks: a change committed late is not skipped.
	termsOverlap = 10 * time.Minute
)

// HubTermsStale is how old the last read of the terms may be once they price the days: the job reads every 15 minutes.
const HubTermsStale = 2 * time.Hour

func init() {
	f := hub.RegisterFeed(&hub.Feed{Name: hub.FeedTeam,
		Sync: func(ctx context.Context, store *db.Store, now time.Time) error {
			cfg, err := hub.ConfigFromEnv()
			if err != nil {
				return err
			}
			_, err = SyncHubTerms(ctx, store, hub.NewClient(cfg, nil), now)
			return err
		},
		// A change committed late is read in the overlap: it is older than the cursor and does not move it.
		Mark: hub.WriteMark(termsCursor, `SELECT MAX(at) FROM (SELECT MAX(stored_at) AS at FROM hub_people
			UNION ALL SELECT MAX(stored_at) FROM hub_pay_terms UNION ALL SELECT MAX(gone_at) FROM hub_pay_terms
			UNION ALL SELECT MAX(stored_at) FROM hub_person_rights UNION ALL SELECT MAX(gone_at) FROM hub_person_rights)`),
		Status: func(ctx context.Context, q ledger.Querier, now time.Time) (hub.FeedStatus, error) {
			st, err := ReadTermsStatus(ctx, q)
			var last *hub.Reading
			if st != nil {
				// A key without read:pay_terms fails nothing here, but the terms are not read.
				last = &hub.Reading{OK: st.OK && !st.NoTerms, Absent: st.Absent, LastOK: st.LastOKAt, Error: st.Error, Stale: HubTermsStale}
			}
			return last.Status(now), err
		}})
	server.Every(HubTermsJob, 15*time.Minute, f.Job)
	hub.AfterFeed = func(ctx context.Context, store *db.Store, now time.Time) error {
		if _, err := Rebuild(ctx, store, now); err != nil {
			return fmt.Errorf("долги после ленты хаба: %w", err)
		}
		return nil
	}
}

// TermsHubFrom is the first day whose accruals take the registry's terms, "" when the tabs' headers.
func TermsHubFrom(ctx context.Context, q ledger.Querier) (string, error) {
	return settingDay(ctx, q, SettingTermsHubFrom)
}

// SetTermsHubFrom sets the first day whose accruals take the registry's terms ("" turns it off).
func SetTermsHubFrom(ctx context.Context, q ledger.Querier, day string, now time.Time) error {
	if day != "" {
		t, err := time.Parse(ts.DateLayout, day)
		if err != nil || t.Format(ts.DateLayout) != day {
			return fmt.Errorf("дата: нужна ГГГГ-ММ-ДД, а не %q", day)
		}
	}
	_, err := q.ExecContext(ctx, `INSERT INTO settings(key, value, note, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		SettingTermsHubFrom, day, termsHubFromNote, ts.Format(now))
	return err
}

const termsHubFromNote = "С какого дня (МСК) начисление дня берёт условия человека (доля, фикс за смену) из реестра людей хаба " +
	"(hub_pay_terms), действующие в этот день; нет условия на день — шапка вкладки, как прежде, и проверка падает. Пусто — " +
	"только шапки вкладок. Ставит и снимает ledger payroll terms-from; откат — --off и пересборка"

// HubTerm is a person's term on a model as the registry serves it.
type HubTerm struct {
	ID        int64  `json:"id"`
	Person    string `json:"person"`
	ModelSlug string `json:"modelSlug"` // Hub's
	Model     string `json:"model"`     // ledger's: settings.hub_model_slugs of the slug, or the slug
	ValidFrom string `json:"validFrom"`
	ValidTo   string `json:"validTo,omitempty"` // "" — it holds now
	ShareBP   int64  `json:"shareBasisPoints"`
	FixMicros int64  `json:"fixMicros"`
	Note      string `json:"note,omitempty"`
}

// Holds says the term holds on the day.
func (h HubTerm) Holds(day string) bool {
	return h.ValidFrom <= day && (h.ValidTo == "" || day <= h.ValidTo)
}

// Rate is the share as the tabs' «Ставка %» holds it: 2500 basis points are 0.25.
func (h HubTerm) Rate() float64 { return float64(h.ShareBP) / 10_000 }

// Terms are the term on a tab of the person: the tab says where the day is posted, the registry what it is paid.
func (h HubTerm) Terms(tab Terms) Terms {
	r := h.Rate()
	bp := h.ShareBP
	fix := h.FixMicros
	return Terms{Model: tab.Model, Name: tab.Name, Person: tab.Person, Rate: &r, ShareBP: &bp, ShiftFix: float64(h.FixMicros) / money.Scale, FixMicros: &fix}
}

// HubTerms are the registry's terms ledger keeps.
type HubTerms []HubTerm

// On is the person's term of the model holding on the day; nil — the registry has none.
func (hs HubTerms) On(person, model, day string) *HubTerm {
	var found *HubTerm
	for i := range hs {
		h := &hs[i]
		if h.Person == person && ledger.Slug(h.Model) == ledger.Slug(model) && h.Holds(day) && (found == nil || h.ValidFrom > found.ValidFrom) {
			found = h
		}
	}
	return found
}

// LoadHubTerms reads the terms the registry serves now (not gone), the model as ledger names it.
func LoadHubTerms(ctx context.Context, q ledger.Querier) (HubTerms, error) {
	slugs, err := hubModelMap(ctx, q)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT hub_id, person, model_slug, valid_from, COALESCE(valid_to, ''), share_bp, fix_micros,
		COALESCE(note, '') FROM hub_pay_terms WHERE gone_at IS NULL ORDER BY person, model_slug, valid_from, hub_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out HubTerms
	for rows.Next() {
		var h HubTerm
		if err := rows.Scan(&h.ID, &h.Person, &h.ModelSlug, &h.ValidFrom, &h.ValidTo, &h.ShareBP, &h.FixMicros, &h.Note); err != nil {
			return nil, err
		}
		h.Model = h.ModelSlug
		if m, ok := slugs[ledger.Slug(h.ModelSlug)]; ok {
			h.Model = m
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// TermsStatus is the last pass over the registry's feed (cursors hub:people:status).
type TermsStatus struct {
	At string `json:"at"`
	OK bool   `json:"ok"`
	// Absent: Hub has no people feed (404, an older Hub): nothing to read, not a failure.
	Absent bool `json:"absent,omitempty"`
	// NoTerms: the key lacks read:pay_terms (payTermsIncluded false): nothing is kept, not a failure.
	NoTerms bool   `json:"noTerms,omitempty"`
	Error   string `json:"error,omitempty"`
	Since   string `json:"since"` // what was asked; "" — everyone
	Next    string `json:"next"`  // the greatest updatedAt served so far
	People  int    `json:"people"`
	Terms   int    `json:"terms"`
	Written int    `json:"written"` // terms new or changed
	// PeopleWritten are the people new or changed (their state, logins, Telegram): with the setting on they move the
	// people projection and the authors of the posts.
	PeopleWritten int `json:"peopleWritten"`
	Gone          int `json:"gone"` // terms Hub no longer serves
	// Rights are the people's rights new or gone (hub_person_rights): submits_shift tells the days of the board «Отчёт».
	Rights int `json:"rights"`
	// LastOKAt is the last pass that read the terms; with NoTerms it stays as it was.
	LastOKAt string `json:"lastOkAt,omitempty"`
}

// ReadTermsStatus reads the last pass; nil — the feed was never read.
func ReadTermsStatus(ctx context.Context, q ledger.Querier) (*TermsStatus, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM cursors WHERE name = ?`, termsStatusCursor).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st TermsStatus
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, fmt.Errorf("%s: %w", termsStatusCursor, err)
	}
	return &st, nil
}

func putTermsCursor(ctx context.Context, q ledger.Querier, name, value string, now time.Time) error {
	_, err := q.ExecContext(ctx, `INSERT INTO cursors(name, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, name, value, ts.Format(now))
	return err
}

// SyncHubTerms reads the registry's people changed since the cursor (less the overlap) and stores them and their terms.
// A Hub without the feed (404) is «nothing yet», a key without read:pay_terms keeps nothing: the status says so and
// the pass succeeds. With settings.payroll_terms_hub_from set, a change of the terms rebuilds the books.
func SyncHubTerms(ctx context.Context, store *db.Store, c *hub.Client, now time.Time) (TermsStatus, error) {
	st := TermsStatus{At: ts.Format(now)}
	if prev, err := ReadTermsStatus(ctx, store.RW); err != nil {
		return st, err
	} else if prev != nil {
		st.LastOKAt = prev.LastOKAt
	}
	var cursor string
	if err := store.RW.QueryRowContext(ctx, `SELECT value FROM cursors WHERE name = ?`, termsCursor).Scan(&cursor); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	st.Next = cursor
	var since time.Time
	var needsPages bool
	if err := store.RO.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM hub_people WHERE working_pages IS NULL)`).Scan(&needsPages); err != nil {
		return st, err
	}
	if cursor != "" && !needsPages {
		t, err := time.Parse(time.RFC3339Nano, cursor)
		if err != nil {
			return st, fmt.Errorf("%s: %q — не время: %w", termsCursor, cursor, err)
		}
		since = t.Add(-termsOverlap)
		st.Since = since.UTC().Format(time.RFC3339)
	}
	save := func() error {
		b, _ := json.Marshal(st)
		_, err := store.RW.ExecContext(ctx, `INSERT INTO cursors(name, value, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, termsStatusCursor, string(b), ts.Format(now))
		return err
	}
	ans, readErr := c.People(ctx, since)
	// The feed was read before when a cursor or a stored person is here: a 404 then is not «nothing yet».
	var known int
	if err := store.RW.QueryRowContext(ctx, `SELECT count(*) FROM hub_people`).Scan(&known); err != nil {
		return st, err
	}
	readBefore := cursor != "" || known > 0
	switch {
	case readErr == nil && !ans.PayTermsIncluded:
		st.OK, st.NoTerms = true, true
		st.Error = "ключу ledger в хабе не дано read:pay_terms — условия реестра не читаются"
		return st, save()
	case readErr == nil:
	case hub.IsAbsent(readErr) && !readBefore:
		st.OK, st.Absent, st.LastOKAt = true, true, st.At
		st.Error = "хаб ещё не отдаёт реестр людей (" + hub.PeoplePath + " — 404)"
		return st, save()
	case hub.IsAbsent(readErr):
		st.Error = "лента реестра людей ответила 404 (" + hub.PeoplePath + "), хотя уже читалась — адрес хаба или его выкатка; ничего не прочитано"
	case hub.IsKeyRefused(readErr):
		st.Error = hub.KeyRefusalText(readErr)
	case hub.IsRefusal(readErr):
		st.Error = readErr.Error()
	default:
		return st, readErr // a cancelled pass: the status stays as it was
	}
	if readErr != nil {
		if err := save(); err != nil {
			return st, err
		}
		return st, errors.New(st.Error)
	}
	tx, err := store.RW.BeginTx(ctx, nil)
	if err != nil {
		return st, err
	}
	defer tx.Rollback()
	next, err := storeRegistry(ctx, tx, ans, now, &st)
	if err != nil {
		return st, err
	}
	if next != "" {
		if err := putTermsCursor(ctx, tx, termsCursor, next, now); err != nil {
			return st, err
		}
		st.Next = next
	}
	if err := tx.Commit(); err != nil {
		return st, err
	}
	st.OK, st.LastOKAt = true, st.At
	if err := save(); err != nil {
		return st, err
	}
	if st.Written+st.Gone+st.PeopleWritten+st.Rights == 0 {
		return st, nil
	}
	from, err := TermsHubFrom(ctx, store.RO)
	if err != nil {
		return st, err
	}
	hubFrom, err := HubFrom(ctx, store.RO)
	if err != nil {
		return st, err
	}
	// The terms move the books from their day; a right moves the days of the board, which count from Hub's report day.
	if from != "" || (st.Rights > 0 && hubFrom != "") {
		if _, err := Rebuild(ctx, store, now); err != nil {
			return st, fmt.Errorf("долги после условий реестра: %w", err)
		}
	}
	return st, nil
}

// storeRegistry writes the people of an answer and their terms, and returns the greatest updatedAt served (or the
// cursor as it was, when nothing is newer).
func storeRegistry(ctx context.Context, tx *sql.Tx, ans *hub.PeopleAnswer, now time.Time, st *TermsStatus) (string, error) {
	at := ts.Format(now)
	next := st.Next
	var nextT time.Time
	if next != "" {
		nextT, _ = time.Parse(time.RFC3339Nano, next)
	}
	for _, p := range ans.People {
		st.People++
		if t, _ := time.Parse(time.RFC3339Nano, p.UpdatedAt); t.After(nextT) {
			nextT, next = t, p.UpdatedAt
		}
		logins := []int64{}
		for _, l := range p.Logins {
			logins = append(logins, l.UserID)
		}
		loginsJSON, _ := json.Marshal(logins)
		pages := make([]string, 0, len(p.WorkingPages))
		for _, page := range p.WorkingPages {
			pages = append(pages, page.PageLabel)
		}
		slices.Sort(pages)
		pagesJSON, _ := json.Marshal(pages)
		res, err := tx.ExecContext(ctx, `INSERT INTO hub_people(hub_id, code, kind, role, state, left_on, updated_at, stored_at,
			display_name, logins, telegram_user_id, report_tag, working_pages) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(hub_id) DO UPDATE SET code = excluded.code, kind = excluded.kind, role = excluded.role, state = excluded.state,
			  left_on = excluded.left_on, updated_at = excluded.updated_at, stored_at = excluded.stored_at,
			  display_name = excluded.display_name, logins = excluded.logins, telegram_user_id = excluded.telegram_user_id,
			  report_tag = excluded.report_tag, working_pages = excluded.working_pages
			WHERE hub_people.code IS NOT excluded.code OR hub_people.kind IS NOT excluded.kind OR hub_people.role IS NOT excluded.role
			  OR hub_people.state IS NOT excluded.state OR hub_people.left_on IS NOT excluded.left_on
			  OR hub_people.updated_at IS NOT excluded.updated_at OR hub_people.display_name IS NOT excluded.display_name
			  OR hub_people.logins IS NOT excluded.logins OR hub_people.telegram_user_id IS NOT excluded.telegram_user_id
			  OR hub_people.report_tag IS NOT excluded.report_tag OR hub_people.working_pages IS NOT excluded.working_pages`,
			p.ID, p.Code, p.Kind, p.Role, p.State, p.LeftOn, p.UpdatedAt, at, p.DisplayName, string(loginsJSON), p.Telegram.UserID,
			p.Telegram.ReportTag, string(pagesJSON))
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			st.PeopleWritten++
		}
		served := map[int64]bool{}
		for _, t := range p.PayTerms {
			st.Terms++
			served[t.ID] = true
			res, err := tx.ExecContext(ctx, `INSERT INTO hub_pay_terms(hub_id, hub_person_id, person, model_slug, model_name, valid_from,
				valid_to, share_bp, fix_micros, note, updated_at, stored_at, gone_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
				ON CONFLICT(hub_id) DO UPDATE SET hub_person_id = excluded.hub_person_id, person = excluded.person,
				  model_slug = excluded.model_slug, model_name = excluded.model_name, valid_from = excluded.valid_from,
				  valid_to = excluded.valid_to, share_bp = excluded.share_bp, fix_micros = excluded.fix_micros, note = excluded.note,
				  updated_at = excluded.updated_at, stored_at = excluded.stored_at, gone_at = NULL
				WHERE hub_pay_terms.hub_person_id IS NOT excluded.hub_person_id OR hub_pay_terms.person IS NOT excluded.person
				  OR hub_pay_terms.model_slug IS NOT excluded.model_slug OR hub_pay_terms.model_name IS NOT excluded.model_name
				  OR hub_pay_terms.valid_from IS NOT excluded.valid_from OR hub_pay_terms.valid_to IS NOT excluded.valid_to
				  OR hub_pay_terms.share_bp IS NOT excluded.share_bp OR hub_pay_terms.fix_micros IS NOT excluded.fix_micros
				  OR hub_pay_terms.note IS NOT excluded.note OR hub_pay_terms.updated_at IS NOT excluded.updated_at
				  OR hub_pay_terms.gone_at IS NOT NULL`,
				t.ID, p.ID, p.Code, t.ModelSlug, t.ModelName, t.ValidFrom, t.ValidTo, *t.ShareBasisPoints, *t.FixPerShiftMills*1000,
				t.Note, t.UpdatedAt, at)
			if err != nil {
				return "", err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				st.Written++
			}
		}
		// A term of this person Hub no longer serves: kept, marked gone.
		rows, err := tx.QueryContext(ctx, `SELECT hub_id FROM hub_pay_terms WHERE hub_person_id = ? AND gone_at IS NULL`, p.ID)
		if err != nil {
			return "", err
		}
		var gone []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return "", err
			}
			if !served[id] {
				gone = append(gone, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", err
		}
		sort.Slice(gone, func(i, j int) bool { return gone[i] < gone[j] })
		for _, id := range gone {
			if _, err := tx.ExecContext(ctx, `UPDATE hub_pay_terms SET gone_at = ? WHERE hub_id = ?`, at, id); err != nil {
				return "", err
			}
			st.Gone++
		}
		n, err := storeRights(ctx, tx, p, now)
		if err != nil {
			return "", err
		}
		st.Rights += n
	}
	return next, nil
}

// storeRights keeps the person's rights as Hub serves them, each with when it was granted (hub_person_rights): a right
// granted again is a new row, a right Hub no longer serves is marked gone and kept — the board's days before it stay
// the board's. A Hub that does not serve the rights (nil) changes nothing. It returns how many rows are new or gone.
func storeRights(ctx context.Context, tx *sql.Tx, p hub.RegistryPerson, now time.Time) (int, error) {
	if p.RightGrants == nil {
		return 0, nil
	}
	at := ts.Format(now)
	changed := 0
	served := map[[2]string]bool{}
	for _, g := range *p.RightGrants {
		t, err := time.Parse(time.RFC3339Nano, g.GrantedAt)
		if err != nil {
			return 0, err
		}
		served[[2]string{g.Right, g.GrantedAt}] = true
		res, err := tx.ExecContext(ctx, `INSERT INTO hub_person_rights(hub_person_id, person, right_name, granted_at, granted_day, stored_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(hub_person_id, right_name, granted_at) DO UPDATE SET person = excluded.person, gone_at = NULL, gone_day = NULL,
			  stored_at = excluded.stored_at
			WHERE hub_person_rights.person IS NOT excluded.person OR hub_person_rights.gone_at IS NOT NULL`,
			p.ID, p.Code, g.Right, g.GrantedAt, ts.Date(t), at)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			changed++
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT right_name, granted_at FROM hub_person_rights WHERE hub_person_id = ? AND gone_at IS NULL
		ORDER BY right_name, granted_at`, p.ID)
	if err != nil {
		return 0, err
	}
	var gone [][2]string
	for rows.Next() {
		var k [2]string
		if err := rows.Scan(&k[0], &k[1]); err != nil {
			rows.Close()
			return 0, err
		}
		if !served[k] {
			gone = append(gone, k)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, k := range gone {
		if _, err := tx.ExecContext(ctx, `UPDATE hub_person_rights SET gone_at = ?, gone_day = ? WHERE hub_person_id = ? AND right_name = ?
			AND granted_at = ?`, at, ts.Date(now), p.ID, k[0], k[1]); err != nil {
			return 0, err
		}
		changed++
	}
	return changed, nil
}

// BoardSpan is a stretch of days a person hands in on the board «Отчёт» (v_board_spans): from the day after the right
// submits_shift was granted to the day before it was taken off ("" — it holds).
type BoardSpan struct {
	Person    string `json:"person"`
	From      string `json:"from"`
	To        string `json:"to,omitempty"`
	GrantedAt string `json:"grantedAt"`
}

// BoardSpans reads every person's days of the board.
func BoardSpans(ctx context.Context, q ledger.Querier) ([]BoardSpan, error) {
	rows, err := q.QueryContext(ctx, `SELECT person, from_day, COALESCE(to_day, ''), granted_at FROM v_board_spans ORDER BY person, from_day`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BoardSpan{}
	for rows.Next() {
		var b BoardSpan
		if err := rows.Scan(&b.Person, &b.From, &b.To, &b.GrantedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// onBoard says whether the person hands in on the board on the day.
func onBoard(spans []BoardSpan, person, day string) bool {
	for _, b := range spans {
		if b.Person == person && b.From <= day && (b.To == "" || day <= b.To) {
			return true
		}
	}
	return false
}

// HubBasisDays says whether a person's day (from the day `from` on) accrues from Hub's handed-in report and not from the
// post: the rule of v_report_pages.basis hub — from settings.payroll_basis_hub_from, a day the person has a counted Hub
// report for or hands in on the board «Отчёт» (v_board_spans). On such a day a post accrues nothing. The view has a row
// only where a usable post, a draft or a Hub report names a page; a board day with nothing but an unusable post is
// the board's all the same, so the board's days are read from v_board_spans too.
func HubBasisDays(ctx context.Context, q ledger.Querier, from string) (func(person, day string) bool, error) {
	hubFrom, err := HubFrom(ctx, q)
	if err != nil {
		return nil, err
	}
	if hubFrom == "" {
		return func(string, string) bool { return false }, nil
	}
	days := map[string]bool{}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT person, report_date FROM v_report_pages WHERE basis = 'hub' AND report_date >= ?`, from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var person, date string
		if err := rows.Scan(&person, &date); err != nil {
			rows.Close()
			return nil, err
		}
		days[person+"\x00"+date] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hubBasis(ctx, q, hubFrom, days)
}

// hubBasis is the rule of HubBasisDays over the days "<person>\x00<date>" with v_report_pages.basis hub.
func hubBasis(ctx context.Context, q ledger.Querier, hubFrom string, days map[string]bool) (func(person, day string) bool, error) {
	if hubFrom == "" {
		return func(string, string) bool { return false }, nil
	}
	spans, err := BoardSpans(ctx, q)
	if err != nil {
		return nil, err
	}
	return func(person, day string) bool {
		return day >= hubFrom && (days[person+"\x00"+day] || onBoard(spans, person, day))
	}, nil
}
