package checks

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/goslingmanagment/ledger/internal/db"
	"github.com/goslingmanagment/ledger/internal/hub"
	"github.com/goslingmanagment/ledger/internal/ts"
)

func TestHubClawbacksCheckStates(t *testing.T) {
	ctx := context.Background()
	s, err := db.Open(filepath.Join(t.TempDir(), "checks_cb.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, ts.MSK)

	// New/absent passes cleanly.
	r := HubClawbacks(ctx, Env{Q: s.RO, Now: now})
	if !r.OK || KeyOf(r.Name) != "hub_chargebacks" {
		t.Fatalf("expected green idle check, got %+v key=%q", r, KeyOf(r.Name))
	}

	// Fresh ok passes.
	if err := hub.WriteClawbacksStatus(ctx, s.RW, hub.ClawbacksStatus{
		State: "ok", Rev: 1, AppliedRev: 1, LastOK: ts.Format(now.Add(-2 * time.Minute)),
	}, now); err != nil {
		t.Fatal(err)
	}
	if r := HubClawbacks(ctx, Env{Q: s.RO, Now: now}); !r.OK {
		t.Fatalf("expected green fresh check, got %+v", r)
	}

	// Stale (>10m) fails.
	if r := HubClawbacks(ctx, Env{Q: s.RO, Now: now.Add(20 * time.Minute)}); r.OK {
		t.Fatalf("expected stale failure, got %+v", r)
	}

	// Held pages fails.
	if err := hub.WriteClawbacksStatus(ctx, s.RW, hub.ClawbacksStatus{
		State: "ok", Rev: 1, AppliedRev: 1, LastOK: ts.Format(now), HeldPages: []string{"page-x"},
	}, now); err != nil {
		t.Fatal(err)
	}
	if r := HubClawbacks(ctx, Env{Q: s.RO, Now: now}); r.OK {
		t.Fatalf("expected heldPages failure, got %+v", r)
	}
}
