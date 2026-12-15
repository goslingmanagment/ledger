package ledger_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/ledger"
	"github.com/goslingmanagment/ledger/internal/money"
)

// A row written in a session on the day of its payment is linked to its proposal too: the moment the row
// was proposed is not when the money moved (2026-12-15: a BTC payment counted 6 minutes late made the
// coin-cost correction take the whole payment off bybit:btc once more).
func TestLineMomentIgnoresTheProposal(t *testing.T) {
	ctx := context.Background()
	s, err := db.Open(filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	event := func(source, id, kind, at string) int64 {
		t.Helper()
		v, _, err := ledger.AddEvent(ctx, s.RW, ledger.Event{Source: source, SourceID: id, Kind: kind, OccurredAt: at, Payload: map[string]string{"id": id}}, now)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	withdrawal := event("bybit", "withdrawal:1", "withdrawal", "2026-12-15T04:18:34+03:00")
	proposal := event("manual", "agent:1", "proposal", "2026-12-15T04:24:14+03:00")
	for num, amount := range map[int]string{1: "296.72", 2: "2.63"} {
		if _, err := s.RW.ExecContext(ctx, `INSERT INTO documents(id, num, date, type, category, counterparty, model, amount, amount_micros, currency, method, status, note, recorded_at, author, origin)
			VALUES (?, ?, '2026-12-15', 'expense', 'Трафик', 'c', '—', ?, ?, 'USD', 'BTC (Bybit)', 'paid', '', 'x', 't', 't')`,
			num, num, amount, int64(money.MustParse(amount))); err != nil {
			t.Fatal(err)
		}
		v := money.MustParse(amount)
		if _, err := ledger.Post(ctx, s.RW, ledger.Entry{EffectiveAt: "2026-12-15", Kind: "document", DocumentID: int64(num), Author: "t",
			Lines: []ledger.Line{{Account: "expense:traffic", Amount: v}, {Account: "bybit:btc", Amount: -v}}}, now); err != nil {
			t.Fatal(err)
		}
	}
	// #1 is the payment itself and was proposed; #2, its network fee, was only proposed.
	if _, err := s.RW.ExecContext(ctx, `INSERT INTO event_links(event_id, document_num, how, decision, created_at)
		VALUES (?, 1, 'note_key', 'recorded', 'x'), (?, 1, 'mark', 'recorded', 'x'), (?, 2, 'mark', 'recorded', 'x')`, withdrawal, proposal, proposal); err != nil {
		t.Fatal(err)
	}
	lines, err := ledger.AccountLines(ctx, s.RO, "bybit:btc")
	if err != nil || len(lines) != 2 {
		t.Fatalf("lines %v %v", lines, err)
	}
	paid := time.Date(2026, 12, 15, 4, 18, 35, 0, time.FixedZone("MSK", 3*3600))
	for _, l := range lines {
		if !l.By(paid) {
			t.Errorf("line %s at %v counts after the payment", l.Amount, l.At)
		}
	}
	if !lines[0].At.Equal(paid.Add(-time.Second)) && !lines[1].At.Equal(paid.Add(-time.Second)) {
		t.Errorf("the payment's line is not at its withdrawal: %v %v", lines[0].At, lines[1].At)
	}
}
