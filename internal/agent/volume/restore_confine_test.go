package volume

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRestoreWithOverwriteReplacesALinkInsteadOfWritingThroughIt(t *testing.T) {
	base := t.TempDir()
	target, outside := filepath.Join(base, "target"), filepath.Join(base, "outside")
	writeFile(t, filepath.Join(outside, "file"), []byte("outside the volume"), 0o644)
	writeFile(t, filepath.Join(outside, "dir", "kept"), []byte("outside the volume"), 0o644)
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "file"), filepath.Join(target, "config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(target, "logs")); err != nil {
		t.Fatal(err)
	}
	s, _ := newStore(t)
	storeArchive(t, s, fileEntry("config", "from the archive"), dirEntry("logs/"), fileEntry("logs/new", "from the archive"))

	if _, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target, Overwrite: true}); err != nil {
		t.Fatal(err)
	}

	tree := snapshot(t, target)
	if !tree["config"].kind.IsRegular() || !tree["logs"].kind.IsDir() || !tree["logs/new"].kind.IsRegular() {
		t.Errorf("config, logs and logs/new are %v, %v and %v; want a file, a directory and a file in place of the links",
			tree["config"].kind, tree["logs"].kind, tree["logs/new"].kind)
	}
	if got, want := paths(t, outside), []string{"dir", "dir/kept", "file"}; !slices.Equal(got, want) {
		t.Errorf("the directory outside the volume holds %q, want %q", got, want)
	}
	if got, _ := os.ReadFile(filepath.Join(outside, "file")); string(got) != "outside the volume" {
		t.Errorf("the file outside the volume now holds %q", got)
	}
}

func TestRestoreRefusesEntriesThatReachOutOfTheVolume(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	writeFile(t, filepath.Join(outside, "secret"), []byte("outside the volume"), 0o644)

	tests := []struct {
		name    string
		archive []entry
	}{
		{"an absolute path", []entry{fileEntry(filepath.Join(outside, "pwned"), "x")}},
		{"a path that climbs out", []entry{fileEntry("../outside/pwned", "x")}},
		{"a path that climbs out from a directory", []entry{dirEntry("a/"), fileEntry("a/../../outside/pwned", "x")}},
		{"a path with a .. that would stay inside", []entry{dirEntry("a/"), fileEntry("a/../b", "x")}},
		{"a directory that climbs out", []entry{dirEntry("../outside/pwned/")}},
		{"a symbolic link that climbs out", []entry{symlinkEntry("../outside/pwned", "secret")}},
		{"a hard link to an absolute path", []entry{linkEntry("stolen", filepath.Join(outside, "secret"))}},
		{"a hard link that climbs out", []entry{linkEntry("stolen", "../outside/secret")}},
		{"a hard link through a symbolic link", []entry{symlinkEntry("escape", outside), linkEntry("stolen", "escape/secret")}},
		{"a file below a symbolic link that leads out", []entry{symlinkEntry("escape", outside), fileEntry("escape/pwned", "x")}},
		{"a file below a relative symbolic link that leads out", []entry{symlinkEntry("escape", "../outside"), fileEntry("escape/pwned", "x")}},
		{"a directory below a symbolic link that leads out", []entry{symlinkEntry("escape", outside), dirEntry("escape/pwned/")}},
		{"a file below a symbolic link that stays inside", []entry{dirEntry("real/"), symlinkEntry("alias", "real"), fileEntry("alias/file", "x")}},
		{"a file two levels below a symbolic link", []entry{symlinkEntry("escape", outside), fileEntry("escape/a/b/pwned", "x")}},
		{"a symbolic link in place of the root", []entry{symlinkEntry("./", outside)}},
	}
	for _, tt := range tests {
		for _, overwrite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, overwrite %v", tt.name, overwrite), func(t *testing.T) {
				target := filepath.Join(base, "target")
				if err := os.Mkdir(target, 0o755); err != nil {
					t.Fatal(err)
				}
				defer os.RemoveAll(target)
				s, _ := newStore(t)
				storeArchive(t, s, tt.archive...)

				res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target, Overwrite: overwrite})

				if !errors.Is(err, errRefused) || res.OK {
					t.Errorf("Restore = %+v, %v; want the entry refused", res, err)
				}
				if got, want := paths(t, base), []string{"outside", "outside/secret", "target"}; !slices.Equal(got[:min(len(got), 3)], want) {
					t.Errorf("next to the volume there is now %q, want %q and the volume", got, want)
				}
				if secret := snapshot(t, outside)["secret"]; secret.nlink != 1 || secret.size != int64(len("outside the volume")) {
					t.Errorf("the file outside the volume has %d names and %d bytes after the restore", secret.nlink, secret.size)
				}
			})
		}
	}
}

func TestRestoreStoresTheTargetOfASymbolicLinkAsItIs(t *testing.T) {
	target := t.TempDir()
	s, _ := newStore(t)
	targets := map[string]string{
		"absolute": "/etc/passwd",
		"climbing": "../../../../etc",
		"dangling": "nowhere/at all",
		"dots":     "./a/../b//c/",
	}
	var archive []entry
	for _, name := range slices.Sorted(maps.Keys(targets)) {
		archive = append(archive, symlinkEntry(name, targets[name]))
	}
	storeArchive(t, s, archive...)

	res, err := Restore(context.Background(), s, prefix, RestoreOptions{Target: target})
	if err != nil {
		t.Fatal(err)
	}

	if res.Warnings != 0 || res.Files != int64(len(targets)) {
		t.Errorf("Result = %+v, want %d entries without warnings", res, len(targets))
	}
	for name, want := range targets {
		if got, err := os.Readlink(filepath.Join(target, name)); err != nil || got != want {
			t.Errorf("%s points to %q (%v), want %q", name, got, err, want)
		}
	}
}
