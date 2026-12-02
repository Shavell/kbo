package retention

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// day returns the backup "d<N>" taken at 02:00 UTC, N days after 2026-11-01.
func day(n int) Backup {
	return Backup{Name: fmt.Sprintf("d%02d", n), Time: time.Date(2026, 11, 1+n, 2, 0, 0, 0, time.UTC)}
}

func daily(from, to int) []Backup {
	var out []Backup
	for n := from; n <= to; n++ {
		out = append(out, day(n))
	}
	return out
}

func failed(b Backup) Backup { b.State = Unsuccessful; return b }
func active(b Backup) Backup { b.State = Active; return b }

func TestPruneWithoutKeepRulesKeepsEverySucceededBackup(t *testing.T) {
	if got := Prune(daily(0, 20), Policy{}, nil); len(got) != 0 {
		t.Fatalf("Prune = %v, want nothing", got)
	}
}

func TestPruneKeepLast(t *testing.T) {
	got := Prune(daily(0, 5), Policy{KeepLast: 2}, nil)
	want := []string{"d00", "d01", "d02", "d03"}
	if !slices.Equal(got, want) {
		t.Fatalf("Prune = %v, want %v (oldest first)", got, want)
	}
}

func TestPruneKeepLastLargerThanTheHistoryDeletesNothing(t *testing.T) {
	if got := Prune(daily(0, 2), Policy{KeepLast: 10}, nil); len(got) != 0 {
		t.Fatalf("Prune = %v, want nothing", got)
	}
}

func TestPruneKeepDailyKeepsTheNewestBackupOfEachDay(t *testing.T) {
	at := func(name string, d, h int) Backup {
		return Backup{Name: name, Time: time.Date(2026, 11, d, h, 0, 0, 0, time.UTC)}
	}
	backups := []Backup{
		at("mon-early", 2, 1), at("mon-late", 2, 23),
		at("tue-early", 3, 1), at("tue-late", 3, 23),
		at("wed-only", 4, 12),
	}
	got := Prune(backups, Policy{KeepDaily: 2}, nil)
	want := []string{"mon-early", "mon-late", "tue-early"}
	if !slices.Equal(got, want) {
		t.Fatalf("Prune = %v, want %v", got, want)
	}
}

func TestPruneKeepDailySkipsDaysWithoutABackup(t *testing.T) {
	// Backups on days 0, 1 and 9: "the last 2 days that have one" are 9 and 1.
	backups := []Backup{day(0), day(1), day(9)}
	got := Prune(backups, Policy{KeepDaily: 2}, nil)
	if want := []string{"d00"}; !slices.Equal(got, want) {
		t.Fatalf("Prune = %v, want %v", got, want)
	}
}

func TestPruneKeepDailyUsesTheGivenTimeZone(t *testing.T) {
	// 22:30 UTC on the 2nd and 00:30 UTC on the 3rd are the same day in
	// Istanbul (UTC+3): the 3rd. In UTC they are two days.
	a := Backup{Name: "a", Time: time.Date(2026, 11, 2, 22, 30, 0, 0, time.UTC)}
	b := Backup{Name: "b", Time: time.Date(2026, 11, 3, 0, 30, 0, 0, time.UTC)}
	istanbul, err := time.LoadLocation("Europe/Istanbul")
	if err != nil {
		t.Skip("time zone database not available:", err)
	}
	if got := Prune([]Backup{a, b}, Policy{KeepDaily: 5}, time.UTC); len(got) != 0 {
		t.Fatalf("in UTC: Prune = %v, want nothing (two days)", got)
	}
	if got := Prune([]Backup{a, b}, Policy{KeepDaily: 5}, istanbul); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("in Istanbul: Prune = %v, want [a] (one day, the newest stays)", got)
	}
}

func TestPruneKeepWeeklyUsesISOWeeks(t *testing.T) {
	// 2026-11-01 is a Sunday (ISO week 44); the 2nd to the 8th are week 45,
	// the 9th to the 15th week 46.
	backups := daily(0, 14)
	got := Prune(backups, Policy{KeepWeekly: 2}, nil)
	kept := keptOf(backups, got)
	if want := []string{"d07", "d14"}; !slices.Equal(kept, want) {
		t.Fatalf("kept = %v, want %v (the Sundays that end weeks 45 and 46)", kept, want)
	}
}

func TestPruneKeepMonthly(t *testing.T) {
	at := func(name string, m time.Month, d int) Backup {
		return Backup{Name: name, Time: time.Date(2026, m, d, 2, 0, 0, 0, time.UTC)}
	}
	backups := []Backup{
		at("sep-01", time.September, 1), at("sep-30", time.September, 30),
		at("oct-15", time.October, 15), at("oct-31", time.October, 31),
		at("nov-01", time.November, 1), at("nov-02", time.November, 2),
	}
	got := Prune(backups, Policy{KeepMonthly: 2}, nil)
	kept := keptOf(backups, got)
	if want := []string{"nov-02", "oct-31"}; !slices.Equal(sorted(kept), sorted(want)) {
		t.Fatalf("kept = %v, want %v", kept, want)
	}
}

func TestPruneKeepsTheUnionOfTheRules(t *testing.T) {
	backups := daily(0, 29) // every day of November 2026
	got := Prune(backups, Policy{KeepLast: 3, KeepWeekly: 2, KeepMonthly: 1}, nil)
	kept := keptOf(backups, got)
	// last 3: d27 d28 d29; weekly: d29 (the newest, week 49 ends 6 Dec), d28 is
	// the Sunday that ends week 48; monthly: d29.
	if want := []string{"d27", "d28", "d29"}; !slices.Equal(kept, want) {
		t.Fatalf("kept = %v, want %v", kept, want)
	}
}

func TestPruneNeverCountsUnsuccessfulBackupsForKeepRules(t *testing.T) {
	// The two newest runs failed. keepLast=1 must still keep the newest good
	// backup, not delete it in favour of a failed one.
	backups := []Backup{day(0), day(1), failed(day(2)), failed(day(3))}
	got := Prune(backups, Policy{KeepLast: 1, KeepFailed: 5}, nil)
	if want := []string{"d00"}; !slices.Equal(got, want) {
		t.Fatalf("Prune = %v, want %v", got, want)
	}
}

func TestPruneKeepFailedKeepsTheNewestFailures(t *testing.T) {
	backups := []Backup{failed(day(0)), failed(day(1)), failed(day(2)), day(3)}
	got := Prune(backups, Policy{KeepFailed: 1}, nil)
	if want := []string{"d00", "d01"}; !slices.Equal(got, want) {
		t.Fatalf("Prune = %v, want %v", got, want)
	}
}

func TestPruneKeepFailedZeroDeletesEveryFailure(t *testing.T) {
	backups := []Backup{failed(day(0)), day(1), failed(day(2))}
	got := Prune(backups, Policy{}, nil)
	if want := []string{"d00", "d02"}; !slices.Equal(got, want) {
		t.Fatalf("Prune = %v, want %v", got, want)
	}
}

func TestPruneNeverDeletesActiveBackups(t *testing.T) {
	backups := []Backup{active(day(0)), day(1), day(2), active(day(3))}
	got := Prune(backups, Policy{KeepLast: 1}, nil)
	if want := []string{"d01"}; !slices.Equal(got, want) {
		t.Fatalf("Prune = %v, want %v", got, want)
	}
}

func TestPruneDoesNotDependOnTheInputOrder(t *testing.T) {
	backups := daily(0, 12)
	backups = append(backups, failed(Backup{Name: "x1", Time: day(3).Time}), failed(Backup{Name: "x2", Time: day(3).Time}))
	policy := Policy{KeepLast: 2, KeepDaily: 4, KeepWeekly: 1, KeepFailed: 1}
	want := Prune(slices.Clone(backups), policy, nil)

	reversed := slices.Clone(backups)
	slices.Reverse(reversed)
	if got := Prune(reversed, policy, nil); !slices.Equal(got, want) {
		t.Fatalf("reversed input: Prune = %v, want %v", got, want)
	}
	// Two failures share a timestamp: the tie is broken by name, so the same
	// one is deleted whatever the order.
	if !slices.Contains(want, "x1") || slices.Contains(want, "x2") {
		t.Fatalf("Prune = %v, want x1 deleted and x2 kept (tie broken by name)", want)
	}
}

func TestPruneOfNothing(t *testing.T) {
	if got := Prune(nil, Policy{KeepLast: 3}, nil); len(got) != 0 {
		t.Fatalf("Prune(nil) = %v, want nothing", got)
	}
}

// keptOf returns the names in backups that are not in pruned, sorted.
func keptOf(backups []Backup, pruned []string) []string {
	var kept []string
	for _, b := range backups {
		if !slices.Contains(pruned, b.Name) {
			kept = append(kept, b.Name)
		}
	}
	return sorted(kept)
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}
