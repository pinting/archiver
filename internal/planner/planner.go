// Package planner decides which pending files go into which bundle.
package planner

import (
	"sort"

	"arkiv/internal/catalog"
)

// Options controls bundle formation.
type Options struct {
	// TargetSize is the size a bundle aims for.
	TargetSize int64
	// MinSize suppresses trailing bundles that did not fill up. Those files
	// stay pending and are picked up by a later run, once more data has
	// accumulated. Ignored when Flush is set.
	MinSize int64
	// Flush emits every bundle regardless of how empty it is.
	Flush bool
	// MaxBundles caps how many bundles a single planning pass produces.
	// Zero means no cap.
	MaxBundles int
}

// Group is one planned bundle.
type Group struct {
	Contents  []catalog.Content
	TotalSize int64
	// Oversize marks a bundle built around a single file that is at least as
	// large as the target. Files are never split, so such a bundle simply
	// exceeds the configured target size.
	Oversize bool
}

// Plan groups pending contents into bundles using first-fit-decreasing bin
// packing against the target size.
//
// Two rules shape the result:
//
//   - A file that is at least as large as the target gets a bundle of its own.
//     It cannot be split, so that bundle is allowed to exceed the target.
//   - Remaining files are packed largest-first into the first bundle that still
//     has room, which keeps bundles close to the target without ever splitting
//     a file across two of them.
func Plan(contents []catalog.Content, opts Options) []Group {
	if opts.TargetSize <= 0 || len(contents) == 0 {
		return nil
	}

	items := make([]catalog.Content, len(contents))
	copy(items, contents)
	// Deterministic order: biggest first, hash as the tie-break.
	sort.Slice(items, func(i, j int) bool {
		if items[i].Size != items[j].Size {
			return items[i].Size > items[j].Size
		}
		return items[i].Hash < items[j].Hash
	})

	var oversize []Group
	var bins []Group

	for _, item := range items {
		if item.Size >= opts.TargetSize {
			oversize = append(oversize, Group{
				Contents:  []catalog.Content{item},
				TotalSize: item.Size,
				Oversize:  true,
			})
			continue
		}
		placed := false
		for i := range bins {
			if bins[i].TotalSize+item.Size <= opts.TargetSize {
				bins[i].Contents = append(bins[i].Contents, item)
				bins[i].TotalSize += item.Size
				placed = true
				break
			}
		}
		if !placed {
			bins = append(bins, Group{
				Contents:  []catalog.Content{item},
				TotalSize: item.Size,
			})
		}
	}

	// Fullest bins first, so that dropping under-filled ones drops the tail.
	sort.SliceStable(bins, func(i, j int) bool { return bins[i].TotalSize > bins[j].TotalSize })

	if !opts.Flush && opts.MinSize > 0 {
		kept := bins[:0]
		for _, b := range bins {
			if b.TotalSize >= opts.MinSize {
				kept = append(kept, b)
			}
		}
		bins = kept
	}

	// Oversize bundles go first: they are complete by definition and there is
	// no reason to make a huge file wait for the rest of the plan.
	groups := append(oversize, bins...)
	if opts.MaxBundles > 0 && len(groups) > opts.MaxBundles {
		groups = groups[:opts.MaxBundles]
	}
	return groups
}

// TotalSize sums the planned bytes across groups.
func TotalSize(groups []Group) int64 {
	var n int64
	for _, g := range groups {
		n += g.TotalSize
	}
	return n
}

// TotalFiles counts the planned files across groups.
func TotalFiles(groups []Group) int {
	n := 0
	for _, g := range groups {
		n += len(g.Contents)
	}
	return n
}
