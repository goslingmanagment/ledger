package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/goslingmanagment/ledger/internal/auth"
	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/server"
	"github.com/goslingmanagment/ledger/internal/ts"
)

// ReversalDeductionsPath is Hub's full snapshot endpoint for owner chargeback deduction decisions.
const ReversalDeductionsPath = "/api/v1/agent/reversal-deductions"

// ClawbacksStatusCursor stores ClawbacksStatus JSON in the cursors table.
const ClawbacksStatusCursor = "hub:clawbacks:status"

// ClawbacksMaxAge is how old a successful snapshot may be before payout prepare and health flag it.
const ClawbacksMaxAge = 10 * time.Minute

// ReversalDeduction is one person/agency deduction row from Hub's snapshot.
type ReversalDeduction struct {
	ID               int64  `json:"id"`
	ReversalID       int64  `json:"reversalId"`
	ReversalKind     string `json:"reversalKind"` // chargeback, refund
	Platform         string `json:"platform"`     // onlyfans, fansly
	TransactionID    int64  `json:"transactionId"`
	PageLabel        string `json:"pageLabel"`
	ModelSlug        string `json:"modelSlug"`
	Target           string `json:"target"` // person, agency
	Person           string `json:"person"`
	ReportDate       string `json:"reportDate"`
	BaseMills        int64  `json:"baseMills"`
	CountedBaseMills int64  `json:"countedBaseMills"`
	State            string `json:"state"` // active, cancelled
	FanName          string `json:"fanName"`
	DecidedAt        string `json:"decidedAt"`
}

// ReversalDeductionPending is one unresolved person target from Hub's snapshot (no fanName / no PII).
type ReversalDeductionPending struct {
	ReversalID       int64  `json:"reversalId"`
	TransactionID    int64  `json:"transactionId"`
	PageLabel        string `json:"pageLabel"`
	ModelSlug        string `json:"modelSlug"`
	Person           string `json:"person"`
	ReportDate       string `json:"reportDate"`
	CountedBaseMills int64  `json:"countedBaseMills"`
	Since            string `json:"since"`
}

// ClawbacksSnapshot is the reply of GET /api/v1/agent/reversal-deductions.
type ClawbacksSnapshot struct {
	Rev         int64                      `json:"rev"`
	HeldPages   []string                   `json:"heldPages"`
	Deductions  []ReversalDeduction        `json:"deductions"`
	Pending     []ReversalDeductionPending `json:"pending"`
	ServerNow   string                     `json:"serverNow"`
	ETag        string                     `json:"-"`
	NotModified bool                       `json:"-"`
}

// ClawbacksStatus is persisted in cursors under ClawbacksStatusCursor.
type ClawbacksStatus struct {
	State      string                     `json:"state"` // new, absent, ok, error
	ETag       string                     `json:"etag,omitempty"`
	Rev        int64                      `json:"rev"`
	AppliedRev int64                      `json:"appliedRev"`
	LastOK     string                     `json:"lastOk,omitempty"`
	Error      string                     `json:"error,omitempty"`
	HeldPages  []string                   `json:"heldPages,omitempty"`
	Pending    []ReversalDeductionPending `json:"pending,omitempty"`
}

// Active reports whether Hub's clawbacks snapshot has ever been read cleanly (past initial 404).
func (s ClawbacksStatus) Active() bool {
	return s.State != "" && s.State != "new" && s.State != "absent"
}

// Problem returns a Russian explanation when an active snapshot is stale, errored, or holding pages.
func (s ClawbacksStatus) Problem(now time.Time) string {
	if !s.Active() {
		return ""
	}
	if s.Error != "" {
		return "вычеты чарджбэков хаба: " + s.Error
	}
	if s.State != "ok" || s.LastOK == "" {
		return "нет успешного чтения вычетов чарджбэков из хаба"
	}
	if len(s.HeldPages) > 0 {
		return fmt.Sprintf("ключ ledger не видит страницы хаба с чарджбэками (%d): выдать доступ в хабе", len(s.HeldPages))
	}
	// The snapshot is mirrored but the books have not taken it yet (the rebuild after it failed or is still running):
	// a payout now would miss the deductions.
	if s.AppliedRev < s.Rev {
		return fmt.Sprintf("вычеты чарджбэков хаба ещё не проведены в долгах (rev %d из %d): пересборка не прошла — ledger payroll rebuild", s.AppliedRev, s.Rev)
	}
	t, err := ts.Parse(s.LastOK)
	if err != nil || now.Sub(t) > ClawbacksMaxAge {
		return "снимок вычетов чарджбэков хаба не обновлялся больше 10 минут: " + s.LastOK
	}
	return ""
}

func validMills(v int64) bool { return v >= 0 && v <= math.MaxInt64/1000 }

func (s *ClawbacksSnapshot) validate() error {
	if s.Rev < 0 || s.HeldPages == nil || s.Deductions == nil || s.Pending == nil || s.ServerNow == "" {
		return errors.New("неполный снимок вычетов чарджбэков хаба")
	}
	if _, err := time.Parse(time.RFC3339Nano, s.ServerNow); err != nil {
		return fmt.Errorf("снимок вычетов чарджбэков: serverNow %q не время", s.ServerNow)
	}
	for _, d := range s.Deductions {
		if d.ID <= 0 || d.ReversalID <= 0 || d.TransactionID <= 0 || d.PageLabel == "" || d.ModelSlug == "" ||
			(d.Target != "person" && d.Target != "agency") ||
			(d.State != "active" && d.State != "cancelled") ||
			!validMills(d.BaseMills) || !validMills(d.CountedBaseMills) || d.BaseMills > d.CountedBaseMills ||
			d.DecidedAt == "" {
			return fmt.Errorf("неверная строка вычета %d", d.ID)
		}
		if d.Target == "person" && (d.Person == "" || !isDay(d.ReportDate)) {
			return fmt.Errorf("строка вычета %d без человека или даты отчёта", d.ID)
		}
		if d.Target == "agency" && d.BaseMills != 0 {
			return fmt.Errorf("строка agency %d с ненулевой базой", d.ID)
		}
	}
	for _, p := range s.Pending {
		if p.ReversalID <= 0 || p.TransactionID <= 0 || p.PageLabel == "" || p.Person == "" || !isDay(p.ReportDate) ||
			!validMills(p.CountedBaseMills) {
			return fmt.Errorf("неверная ожидающая строка возврата %d", p.ReversalID)
		}
	}
	return nil
}

// ReversalDeductions reads Hub's full snapshot of owner chargeback deduction decisions.
func (c *Client) ReversalDeductions(ctx context.Context, ifNoneMatch string) (ClawbacksSnapshot, error) {
	var snap ClawbacksSnapshot
	raw, etag, notMod, err := c.getWithETag(ctx, "reversal-deductions", ReversalDeductionsPath, ifNoneMatch)
	if err != nil {
		return snap, err
	}
	if notMod {
		snap.ETag = etag
		if snap.ETag == "" {
			snap.ETag = ifNoneMatch
		}
		snap.NotModified = true
		return snap, nil
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return snap, refusef("хаб reversal-deductions: неверный JSON (%v)", err)
	}
	if err := snap.validate(); err != nil {
		return snap, refusef("хаб reversal-deductions: %v", err)
	}
	snap.ETag = etag
	return snap, nil
}

// ReadClawbacksStatus reads the last clawbacks sync status from cursors.
func ReadClawbacksStatus(ctx context.Context, q ledger.Querier) (ClawbacksStatus, error) {
	st := ClawbacksStatus{State: "new"}
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM cursors WHERE name = ?`, ClawbacksStatusCursor).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return st, fmt.Errorf("%s: %w", ClawbacksStatusCursor, err)
	}
	if st.State == "" {
		st.State = "new"
	}
	return st, nil
}

// WriteClawbacksStatus persists ClawbacksStatus JSON into cursors.
func WriteClawbacksStatus(ctx context.Context, q ledger.Querier, st ClawbacksStatus, now time.Time) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO cursors(name, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		ClawbacksStatusCursor, string(raw), ts.Format(now))
	return err
}

// AfterClawbacks refreshes payroll (reconcileClawbacks + FIFO) after a snapshot update.
var AfterClawbacks func(context.Context, *db.Store, time.Time) error

var clawbackSyncMu sync.Mutex

func init() {
	f := RegisterFeed(&Feed{Name: FeedClawbacks,
		Sync: func(ctx context.Context, store *db.Store, now time.Time) error {
			_, err := SyncConfiguredClawbacks(ctx, store, now)
			return err
		},
		// The snapshot's rev: the mirror is written with it in one transaction.
		Mark: func(ctx context.Context, q ledger.Querier) (string, error) {
			st, err := ReadClawbacksStatus(ctx, q)
			if err != nil || st.LastOK == "" {
				return "", err
			}
			return strconv.FormatInt(st.Rev, 10), nil
		},
		Status: func(ctx context.Context, q ledger.Querier, now time.Time) (FeedStatus, error) {
			st, err := ReadClawbacksStatus(ctx, q)
			return FeedStatus{State: st.State, LastOK: st.LastOK, Problem: st.Problem(now)}, err
		}})
	server.Every("hub-clawbacks", time.Minute, f.Job)
	server.Register(func(s *server.Server) {
		s.Mux.Handle("POST /v1/hub/clawbacks/sync", auth.RequireAny(s, []string{auth.ScopePayouts, auth.ScopeDecide}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Hub's ping gives up after a few seconds; its disconnect must not cancel the rebuild mid-transaction.
			st, err := SyncConfiguredClawbacks(context.WithoutCancel(r.Context()), s.Store, time.Now())
			if err != nil {
				s.Log.Error("hub clawbacks sync", "key", auth.KeyName(r.Context()), "err", err)
				server.WriteError(w, http.StatusBadGateway, err.Error())
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "status": st})
		})))
	})
}

// SyncConfiguredClawbacks reads Hub config from env/credentials and runs SyncClawbacks.
func SyncConfiguredClawbacks(ctx context.Context, store *db.Store, now time.Time) (ClawbacksStatus, error) {
	cfg, err := ConfigFromEnv()
	if err != nil {
		prev, _ := ReadClawbacksStatus(ctx, store.RO)
		if prev.Active() {
			prev.State = "error"
			prev.Error = err.Error()
			_ = writeTx(ctx, store, func(tx *sql.Tx) error { return WriteClawbacksStatus(ctx, tx, prev, now) })
		}
		return prev, err
	}
	return SyncClawbacks(ctx, store, NewClient(cfg, nil), now)
}

// SyncClawbacks fetches Hub's snapshot (with ETag), upserts hub_clawbacks and cursors status,
// and triggers AfterClawbacks when data changed or appliedRev lags behind rev.
func SyncClawbacks(ctx context.Context, store *db.Store, c *Client, now time.Time) (ClawbacksStatus, error) {
	clawbackSyncMu.Lock()
	defer clawbackSyncMu.Unlock()

	prev, err := ReadClawbacksStatus(ctx, store.RO)
	if err != nil {
		return prev, err
	}
	snap, readErr := c.ReversalDeductions(ctx, prev.ETag)
	if readErr != nil {
		next := prev
		if IsAbsent(readErr) && prev.LastOK == "" {
			next.State = "absent"
			next.Error = ""
			if err := writeTx(ctx, store, func(tx *sql.Tx) error { return WriteClawbacksStatus(ctx, tx, next, now) }); err != nil {
				return next, err
			}
			return next, nil
		}
		next.State = "error"
		next.Error = readErr.Error()
		if err := writeTx(ctx, store, func(tx *sql.Tx) error { return WriteClawbacksStatus(ctx, tx, next, now) }); err != nil {
			return next, errors.Join(readErr, err)
		}
		return next, readErr
	}

	nowStr := ts.Format(now)
	if snap.NotModified {
		next := prev
		next.State = "ok"
		next.LastOK = nowStr
		next.Error = ""
		if snap.ETag != "" {
			next.ETag = snap.ETag
		}
		if err := writeTx(ctx, store, func(tx *sql.Tx) error { return WriteClawbacksStatus(ctx, tx, next, now) }); err != nil {
			return next, err
		}
		if next.AppliedRev < next.Rev && AfterClawbacks != nil {
			if err := AfterClawbacks(ctx, store, now); err != nil {
				return next, err
			}
			return ReadClawbacksStatus(ctx, store.RO)
		}
		return next, nil
	}

	next := ClawbacksStatus{
		State:      "ok",
		ETag:       snap.ETag,
		Rev:        snap.Rev,
		AppliedRev: prev.AppliedRev,
		LastOK:     nowStr,
		HeldPages:  snap.HeldPages,
		Pending:    snap.Pending,
	}
	err = writeTx(ctx, store, func(tx *sql.Tx) error {
		seen := make(map[int64]bool, len(snap.Deductions))
		for _, d := range snap.Deductions {
			seen[d.ID] = true
			_, err := tx.ExecContext(ctx, `INSERT INTO hub_clawbacks(
					id, reversal_id, reversal_kind, platform, transaction_id, page_label, model_slug,
					target, person, report_date, base_mills, counted_base_mills, state, fan_name, decided_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(id) DO UPDATE SET
					reversal_id = excluded.reversal_id,
					reversal_kind = excluded.reversal_kind,
					platform = excluded.platform,
					transaction_id = excluded.transaction_id,
					page_label = excluded.page_label,
					model_slug = excluded.model_slug,
					target = excluded.target,
					person = excluded.person,
					report_date = excluded.report_date,
					base_mills = excluded.base_mills,
					counted_base_mills = excluded.counted_base_mills,
					state = excluded.state,
					fan_name = excluded.fan_name,
					decided_at = excluded.decided_at,
					updated_at = excluded.updated_at`,
				d.ID, d.ReversalID, d.ReversalKind, d.Platform, d.TransactionID, d.PageLabel, d.ModelSlug,
				d.Target, d.Person, d.ReportDate, d.BaseMills, d.CountedBaseMills, d.State, d.FanName, d.DecidedAt, nowStr)
			if err != nil {
				return err
			}
		}
		// Any previously mirrored row missing from a complete snapshot (when no pages are held) cannot stay active.
		if len(snap.HeldPages) == 0 {
			rows, err := tx.QueryContext(ctx, `SELECT id FROM hub_clawbacks WHERE state = 'active'`)
			if err != nil {
				return err
			}
			var stale []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				if !seen[id] {
					stale = append(stale, id)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			for _, id := range stale {
				if _, err := tx.ExecContext(ctx, `UPDATE hub_clawbacks SET state = 'cancelled', updated_at = ? WHERE id = ?`, nowStr, id); err != nil {
					return err
				}
			}
		}
		return WriteClawbacksStatus(ctx, tx, next, now)
	})
	if err != nil {
		return next, err
	}
	if AfterClawbacks != nil {
		if err := AfterClawbacks(ctx, store, now); err != nil {
			return next, err
		}
		return ReadClawbacksStatus(ctx, store.RO)
	}
	return next, nil
}
