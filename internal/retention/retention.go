// Package retention decides which backups of a schedule are deleted.
package retention

import (
	"cmp"
	"slices"
	"time"
)

// State is what matters about a backup for retention.
type State int

const (
	// Succeeded: every part of the backup completed.
	Succeeded State = iota
	// Unsuccessful: the backup failed or failed partially.
	Unsuccessful
	// Active: the backup still runs, or is being deleted. Never pruned.
	Active
)

// Backup is one backup of a schedule.
type Backup struct {
	Name string
	// Time orders the backups: when the run started.
	Time  time.Time
	State State
	// Parents are the backups this one's incremental volume copies are
	// based on: they are kept as long as this one is.
	Parents []string
}

// Policy says what to keep. A keep rule with the value 0 is not set.
type Policy struct {
	// KeepLast keeps the newest N succeeded backups.
	KeepLast int
	// KeepDaily keeps the newest succeeded backup of each of the newest N
	// days that have one; KeepWeekly and KeepMonthly do the same for ISO
	// weeks and calendar months.
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	// KeepFailed keeps the newest N unsuccessful backups.
	KeepFailed int
}

// Prune returns the names of the backups to delete, oldest first.
//
// A succeeded backup is kept when any keep rule keeps it; when no keep rule
// is set, every succeeded backup is kept. Unsuccessful backups never count
// for the keep rules, so a failed run cannot push out a good backup; the
// newest KeepFailed of them are kept. Active backups are never deleted.
// Finally every backup that a kept or active backup depends on (Parents,
// and theirs) is kept too, whatever its state: a backup's data is never
// deleted while another one needs it for a restore. Days, weeks and months
// are taken in loc (UTC when nil).
func Prune(backups []Backup, p Policy, loc *time.Location) []string {
	if loc == nil {
		loc = time.UTC
	}
	var succeeded, unsuccessful []Backup
	for _, b := range backups {
		switch b.State {
		case Succeeded:
			succeeded = append(succeeded, b)
		case Unsuccessful:
			unsuccessful = append(unsuccessful, b)
		}
	}
	newestFirst(succeeded)
	newestFirst(unsuccessful)

	keep := map[string]bool{}
	if p.KeepLast <= 0 && p.KeepDaily <= 0 && p.KeepWeekly <= 0 && p.KeepMonthly <= 0 {
		for _, b := range succeeded {
			keep[b.Name] = true
		}
	}
	for i, b := range succeeded {
		if i < p.KeepLast {
			keep[b.Name] = true
		}
	}
	keepNewestPerPeriod(succeeded, p.KeepDaily, keep, func(t time.Time) [2]int {
		t = t.In(loc)
		return [2]int{t.Year(), t.YearDay()}
	})
	keepNewestPerPeriod(succeeded, p.KeepWeekly, keep, func(t time.Time) [2]int {
		year, week := t.In(loc).ISOWeek()
		return [2]int{year, week}
	})
	keepNewestPerPeriod(succeeded, p.KeepMonthly, keep, func(t time.Time) [2]int {
		t = t.In(loc)
		return [2]int{t.Year(), int(t.Month())}
	})
	for i, b := range unsuccessful {
		if i < p.KeepFailed {
			keep[b.Name] = true
		}
	}

	keepParents(backups, keep)

	var prune []Backup
	for _, b := range append(succeeded, unsuccessful...) {
		if !keep[b.Name] {
			prune = append(prune, b)
		}
	}
	slices.SortFunc(prune, func(a, b Backup) int { return -newer(a, b) })
	names := make([]string, len(prune))
	for i, b := range prune {
		names[i] = b.Name
	}
	return names
}

// keepParents adds to keep the parents of every kept or active backup, and
// theirs.
func keepParents(backups []Backup, keep map[string]bool) {
	parents := make(map[string][]string, len(backups))
	var pending []string
	for _, b := range backups {
		parents[b.Name] = b.Parents
		if keep[b.Name] || b.State == Active {
			pending = append(pending, b.Name)
		}
	}
	for len(pending) > 0 {
		name := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, p := range parents[name] {
			if !keep[p] {
				keep[p] = true
				pending = append(pending, p)
			}
		}
	}
}

// keepNewestPerPeriod marks the newest backup of each of the newest n
// periods that hold a backup. backups are sorted newest first.
func keepNewestPerPeriod(backups []Backup, n int, keep map[string]bool, period func(time.Time) [2]int) {
	var last [2]int
	kept := 0
	for _, b := range backups {
		if kept >= n {
			return
		}
		if p := period(b.Time); kept == 0 || p != last {
			keep[b.Name] = true
			last = p
			kept++
		}
	}
}

// newer orders two backups newest first, by time and then by name so that
// the result does not depend on the input order.
func newer(a, b Backup) int {
	if c := b.Time.Compare(a.Time); c != 0 {
		return c
	}
	return cmp.Compare(b.Name, a.Name)
}

func newestFirst(backups []Backup) { slices.SortFunc(backups, newer) }
