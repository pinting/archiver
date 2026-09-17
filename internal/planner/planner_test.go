package planner

import (
	"fmt"
	"testing"

	"arkiv/internal/catalog"
)

func contents(sizes ...int64) []catalog.Content {
	out := make([]catalog.Content, len(sizes))
	for i, s := range sizes {
		out[i] = catalog.Content{
			Hash: fmt.Sprintf("%064d", i),
			Path: fmt.Sprintf("/data/file%02d", i),
			Size: s,
		}
	}
	return out
}

func TestPlanRespectsTargetSize(t *testing.T) {
	groups := Plan(contents(30, 30, 30, 30, 10), Options{TargetSize: 100})
	for i, g := range groups {
		if g.Oversize {
			t.Fatalf("group %d unexpectedly oversize", i)
		}
		if g.TotalSize > 100 {
			t.Fatalf("group %d totals %d, over the target of 100", i, g.TotalSize)
		}
	}
	if got := TotalSize(groups); got != 130 {
		t.Fatalf("planned %d bytes, want 130", got)
	}
	if got := TotalFiles(groups); got != 5 {
		t.Fatalf("planned %d files, want 5", got)
	}
}

func TestPlanGivesOversizeFilesTheirOwnBundle(t *testing.T) {
	// 250 and 100 are both >= the 100 target and cannot be split.
	groups := Plan(contents(250, 100, 40, 30), Options{TargetSize: 100})

	if len(groups) != 3 {
		t.Fatalf("got %d groups, want 3 (two oversize + one packed)", len(groups))
	}
	if !groups[0].Oversize || groups[0].TotalSize != 250 {
		t.Fatalf("first group should be the 250-byte file alone, got %+v", groups[0])
	}
	if len(groups[0].Contents) != 1 {
		t.Fatalf("an oversize bundle must hold exactly one file, got %d", len(groups[0].Contents))
	}
	if !groups[1].Oversize || groups[1].TotalSize != 100 {
		t.Fatalf("second group should be the 100-byte file alone, got %+v", groups[1])
	}
	if groups[2].Oversize || groups[2].TotalSize != 70 {
		t.Fatalf("third group should hold 40+30, got %+v", groups[2])
	}
}

func TestPlanNeverSplitsAFile(t *testing.T) {
	items := contents(60, 60, 60)
	groups := Plan(items, Options{TargetSize: 100})

	seen := map[string]int{}
	for _, g := range groups {
		for _, c := range g.Contents {
			seen[c.Hash]++
		}
	}
	if len(seen) != 3 {
		t.Fatalf("expected 3 distinct files, got %d", len(seen))
	}
	for hash, n := range seen {
		if n != 1 {
			t.Fatalf("file %s appears in %d bundles; files must never be split", hash, n)
		}
	}
	if len(groups) != 3 {
		t.Fatalf("three 60-byte files cannot share a 100-byte bundle; got %d groups", len(groups))
	}
}

func TestPlanPacksTightly(t *testing.T) {
	// First-fit-decreasing should fit 70+30 and 60+40 into two full bundles.
	groups := Plan(contents(70, 60, 40, 30), Options{TargetSize: 100})
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want 2", len(groups))
	}
	for _, g := range groups {
		if g.TotalSize != 100 {
			t.Fatalf("expected both bundles to fill exactly, got %d", g.TotalSize)
		}
	}
}

func TestPlanHoldsBackUnderfilledBundles(t *testing.T) {
	items := contents(70, 30, 5)

	held := Plan(items, Options{TargetSize: 100, MinSize: 100})
	if len(held) != 1 {
		t.Fatalf("got %d groups, want 1 (the 5-byte leftover should wait)", len(held))
	}
	if held[0].TotalSize != 100 {
		t.Fatalf("kept bundle totals %d, want 100", held[0].TotalSize)
	}

	flushed := Plan(items, Options{TargetSize: 100, MinSize: 100, Flush: true})
	if len(flushed) != 2 {
		t.Fatalf("flush should emit every bundle, got %d", len(flushed))
	}
	if TotalFiles(flushed) != 3 {
		t.Fatalf("flush should cover all 3 files, got %d", TotalFiles(flushed))
	}
}

func TestPlanMinSizeDoesNotHoldBackOversize(t *testing.T) {
	// A single huge file is complete on its own and must not be held back by
	// a min-size rule that it already satisfies.
	groups := Plan(contents(500), Options{TargetSize: 100, MinSize: 1000})
	if len(groups) != 1 || !groups[0].Oversize {
		t.Fatalf("oversize bundle should be emitted, got %+v", groups)
	}
}

func TestPlanMaxBundles(t *testing.T) {
	groups := Plan(contents(100, 100, 100, 100), Options{TargetSize: 100, MaxBundles: 2})
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want 2", len(groups))
	}
}

func TestPlanEmptyAndInvalidInput(t *testing.T) {
	if got := Plan(nil, Options{TargetSize: 100}); got != nil {
		t.Fatalf("expected nil for no input, got %v", got)
	}
	if got := Plan(contents(10), Options{TargetSize: 0}); got != nil {
		t.Fatalf("expected nil for a zero target, got %v", got)
	}
}

func TestPlanIsDeterministic(t *testing.T) {
	items := contents(10, 40, 25, 25, 80, 5)
	a := Plan(items, Options{TargetSize: 100})
	b := Plan(items, Options{TargetSize: 100})
	if len(a) != len(b) {
		t.Fatalf("group counts differ: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i].TotalSize != b[i].TotalSize || len(a[i].Contents) != len(b[i].Contents) {
			t.Fatalf("group %d differs between runs", i)
		}
		for j := range a[i].Contents {
			if a[i].Contents[j].Hash != b[i].Contents[j].Hash {
				t.Fatalf("group %d entry %d differs between runs", i, j)
			}
		}
	}
}
