package integration

import (
	"cmp"
	"slices"
	"time"
)

// Declaration sources, weakest first.
const (
	SourceDefinition = "definition"
	SourceDesign     = "design"
	SourceActual     = "actual"
)

func sourceRank(s string) int {
	switch s {
	case SourceActual:
		return 3
	case SourceDesign:
		return 2
	case SourceDefinition:
		return 1
	}
	return 0
}

// Run is what subject grouping needs to know about one chain run.
type Run struct {
	ID      string
	Created time.Time
	// Parent is the run this one continues: the resumed source, or the origin run of an
	// integration run. Empty for a root.
	Parent string
	// PR is the captured publish target, or 0.
	PR int
	// Target says the run takes part in the comparison (running, or queued for
	// integration).
	Target bool
	// Source and Paths are the run's best declaration ("" = none). Stale means a later
	// design revision declared nothing usable.
	Source string
	Paths  []string
	Stale  bool
}

// Subject is one piece of work: every run that continues the same root or publishes the
// same pull request.
type Subject struct {
	ID    string
	PR    int
	RunID string // the run the declaration comes from, else the newest target run
	// Source is "" when nothing was declared.
	Source string
	Paths  []string
	Stale  bool
	// Members are every run of the subject, also those no longer compared.
	Members []string
}

// Subjects groups runs and returns the subjects that have a target run, ordered by ID.
func Subjects(runs []Run) []Subject {
	byID := map[string]Run{}
	for _, r := range runs {
		byID[r.ID] = r
	}
	root := func(id string) string {
		seen := map[string]bool{}
		for !seen[id] {
			seen[id] = true
			p := byID[id].Parent
			if _, ok := byID[p]; !ok {
				break
			}
			id = p
		}
		return id
	}
	// Roots that share a pull request are merged into the oldest of them.
	sorted := slices.Clone(runs)
	slices.SortFunc(sorted, func(a, b Run) int {
		ra, rb := byID[root(a.ID)], byID[root(b.ID)]
		return cmp.Or(ra.Created.Compare(rb.Created), cmp.Compare(ra.ID, rb.ID))
	})
	alias := map[string]string{}
	find := func(id string) string {
		for alias[id] != "" {
			id = alias[id]
		}
		return id
	}
	byPR := map[int]string{}
	for _, r := range sorted {
		if r.PR <= 0 {
			continue
		}
		k := find(root(r.ID))
		if first, ok := byPR[r.PR]; !ok {
			byPR[r.PR] = k
		} else if f := find(first); f != k {
			older, newer := f, k
			if byID[newer].Created.Before(byID[older].Created) {
				older, newer = newer, older
			}
			alias[newer] = older
		}
	}
	best := map[string]*Run{}
	prs := map[string]int{}
	for i := range runs {
		r := &runs[i]
		if !r.Target {
			continue
		}
		k := find(root(r.ID))
		if r.PR > 0 {
			prs[k] = r.PR
		}
		b := best[k]
		if b == nil || cmp.Or(cmp.Compare(sourceRank(r.Source), sourceRank(b.Source)), r.Created.Compare(b.Created), cmp.Compare(r.ID, b.ID)) > 0 {
			best[k] = r
		}
	}
	members := map[string][]string{}
	for _, r := range sorted {
		k := find(root(r.ID))
		members[k] = append(members[k], r.ID)
	}
	out := []Subject{}
	for k, r := range best {
		out = append(out, Subject{ID: k, PR: prs[k], RunID: r.ID, Source: r.Source, Paths: r.Paths, Stale: r.Stale, Members: members[k]})
	}
	slices.SortFunc(out, func(a, b Subject) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// Pair is one shared path of two subjects, with A < B.
type Pair struct{ A, B, Path string }

// Overlaps returns every pair of subjects and each path they share.
func Overlaps(subjects []Subject) []Pair {
	var out []Pair
	for i, a := range subjects {
		for _, b := range subjects[i+1:] {
			x, y := a.ID, b.ID
			if x > y {
				x, y = y, x
			}
			for _, p := range Shared(a.Paths, b.Paths) {
				out = append(out, Pair{x, y, p})
			}
		}
	}
	return out
}
