package month

import (
	"slices"
	"testing"
)

func TestOverlayRestoresWorkAndVanishedRegistryTabsInOrder(t *testing.T) {
	tabs := []Tab{{Model: "Alpha", Name: "Alice", Days: map[string]float64{"2026-11-01": 2}}}
	snap := map[string]map[string]float64{
		"Alpha/Alice":      {"2026-12-01": 3},
		"Alpha/реестр bob": {"2026-12-02": 5, "2026-12-01": 4, "2026-11-01": 7},
		"Beta/Alice":       {"2026-12-05": 1},
		"Beta/Bob":         {"2026-12-01": 0, "2026-11-01": 1},
	}
	over, diffs := OverlayPayroll(tabs, snap, "2026-12")
	if len(over) != 3 || len(diffs) != 4 || !slices.IsSorted(diffs) || !slices.Equal(over[0].Worked, []string{"2026-12-01"}) || over[0].Days["2026-11-01"] != 2 {
		t.Fatalf("restored days: %+v %v", over, diffs)
	}
	if !over[1].ledgerOnly || over[1].Model != "Alpha" || over[1].Person != "bob" || !slices.Equal(over[1].Worked, []string{"2026-12-01", "2026-12-02"}) || over[1].Days["2026-12-02"] != 5 || over[2].Person != "" {
		t.Fatalf("restored tabs: %+v", over)
	}
	if len(tabs[0].Worked) != 0 || len(tabs[0].Days) != 1 {
		t.Fatal("overlay mutated its input")
	}
}

func TestOverlayAppliesSharedTabPayOnce(t *testing.T) {
	tabs := []Tab{
		{Model: "Alpha", Name: "Alice", Person: "alice", Days: map[string]float64{"2026-12-01": 2}},
		{Model: "Alpha", Name: "Alice", Person: "bob", Days: map[string]float64{"2026-12-01": 3}, ledgerOnly: true},
	}
	snap := PayrollOf(tabs, "2026-12")
	if snap["Alpha/Alice"]["2026-12-01"] != 5 {
		t.Fatalf("snapshot: %v", snap)
	}
	if _, diffs := OverlayPayroll(tabs, snap, "2026-12"); len(diffs) != 0 {
		t.Fatalf("unchanged: %v", diffs)
	}
	snap["Alpha/Alice"]["2026-12-01"] = 6
	out, diffs := OverlayPayroll(tabs, snap, "2026-12")
	if len(diffs) != 1 || PayrollOf(out, "2026-12")["Alpha/Alice"]["2026-12-01"] != 6 {
		t.Fatalf("double counted: %+v %v", out, diffs)
	}
}
