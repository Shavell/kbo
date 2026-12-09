package retention

import (
	"slices"
	"testing"
)

// chain makes each backup's incremental copies depend on the one before,
// starting a new chain at every index in fulls.
func chain(backups []Backup, fulls ...int) []Backup {
	for i := range backups {
		if i > 0 && !slices.Contains(fulls, i) {
			backups[i].Parents = []string{backups[i-1].Name}
		}
	}
	return backups
}

func TestPruneKeepsTheParentsOfKeptBackups(t *testing.T) {
	// d00 full, d01..d03 on it; d04 full, d05 on it.
	backups := chain(daily(0, 5), 4)
	if got := Prune(backups, Policy{KeepLast: 2}, nil); !slices.Equal(got, []string{"d00", "d01", "d02", "d03"}) {
		t.Errorf("Prune = %v, want the old chain only", got)
	}
	// Keeping d03 keeps its whole chain.
	if got := Prune(backups, Policy{KeepLast: 3}, nil); len(got) != 0 {
		t.Errorf("Prune = %v, want nothing: d03 needs d00 to d02", got)
	}
}

func TestPruneKeepsParentsThatFailedOtherwise(t *testing.T) {
	// A partially failed backup whose volume copy completed can be a parent.
	backups := chain(daily(0, 2))
	backups[1] = failed(backups[1])
	got := Prune(backups, Policy{KeepLast: 1, KeepFailed: 0}, nil)
	if len(got) != 0 {
		t.Errorf("Prune = %v, want nothing: d02 depends on d01 and d00", got)
	}
}

func TestPruneKeepsTheParentsOfARunningBackup(t *testing.T) {
	backups := chain(daily(0, 2), 2)
	backups = append(backups, active(day(3)))
	backups[3].Parents = []string{"d01"}
	if got := Prune(backups, Policy{KeepLast: 1}, nil); len(got) != 0 {
		t.Errorf("Prune = %v, want nothing: the running d03 is based on d01, which is based on d00", got)
	}
}

func TestPruneIgnoresParentsItDoesNotKnow(t *testing.T) {
	backups := daily(0, 1)
	backups[0].Parents = []string{"elsewhere"}
	if got := Prune(backups, Policy{KeepLast: 1}, nil); !slices.Equal(got, []string{"d00"}) {
		t.Errorf("Prune = %v, want d00", got)
	}
}
