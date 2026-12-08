package volume

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
)

func TestBackupDeliversTheSizeOfTheHeaderWhenAFileChanges(t *testing.T) {
	original := random(copyBufferSize+1000, 3)
	tests := []struct {
		name    string
		change  func(path string) error
		want    []byte
		warning string
	}{
		{
			name:    "a file that shrinks is padded with zeros",
			change:  func(path string) error { return os.Truncate(path, 1000) },
			want:    append(slices.Clone(original[:1000]), make([]byte, copyBufferSize)...),
			warning: "shrank by 262144 bytes",
		},
		{
			name:    "a file that is emptied is all zeros",
			change:  func(path string) error { return os.Truncate(path, 0) },
			want:    make([]byte, len(original)),
			warning: "shrank by 263144 bytes",
		},
		{
			name: "a file that grows is cut",
			change: func(path string) error {
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = f.Write([]byte("appended while the backup ran"))
				return err
			},
			want:    original,
			warning: "grew while it was read",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := t.TempDir()
			writeFile(t, filepath.Join(src, "changing"), original, 0o644)
			writeFile(t, filepath.Join(src, "next"), []byte("the entry after it"), 0o644)
			s, _ := newStore(t)

			res, err := Backup(context.Background(), s, prefix, BackupOptions{
				Source: src,
				afterStat: func(rel string) {
					if rel == "changing" {
						if err := tt.change(filepath.Join(src, rel)); err != nil {
							t.Error(err)
						}
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			entries := readArchive(t, s)
			changing := find(t, entries, "changing")
			if changing.hdr.Size != int64(len(original)) || !bytes.Equal(changing.data, tt.want) {
				t.Errorf("the entry promises %d bytes and holds %d that differ from the expected ones; want %d",
					changing.hdr.Size, len(changing.data), len(original))
			}
			if next := find(t, entries, "next"); string(next.data) != "the entry after it" {
				t.Errorf("the entry after the changed file holds %q; the archive lost its alignment", next.data)
			}
			desc, err := artifact.ReadDescriptor(context.Background(), s, prefix)
			if err != nil {
				t.Fatal(err)
			}
			if res.Warnings != 1 || desc.WarningCount != 1 || len(desc.Warnings) != 1 {
				t.Fatalf("Result counts %d warnings, the descriptor %d with the texts %q; want one", res.Warnings, desc.WarningCount, desc.Warnings)
			}
			if w := desc.Warnings[0]; !strings.HasPrefix(w, "changing: ") || !strings.Contains(w, tt.warning) {
				t.Errorf("warning %q does not name the file and say %q", w, tt.warning)
			}
		})
	}
}

func TestBackupWarnsAboutAFileThatDisappears(t *testing.T) {
	tests := []struct {
		name string
		// during names the entry whose examination makes "gone" disappear.
		during string
	}{
		{name: "after the directory was listed", during: "first"},
		{name: "after the file was examined", during: "gone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := t.TempDir()
			for _, name := range []string{"first", "gone", "last"} {
				writeFile(t, filepath.Join(src, name), []byte(name), 0o644)
			}
			s, _ := newStore(t)

			res, err := Backup(context.Background(), s, prefix, BackupOptions{
				Source: src,
				afterStat: func(rel string) {
					if rel == tt.during {
						if err := os.Remove(filepath.Join(src, "gone")); err != nil {
							t.Error(err)
						}
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			if got, want := names(readArchive(t, s)), []string{"./", "first", "last"}; !slices.Equal(got, want) {
				t.Errorf("archive holds %q, want %q", got, want)
			}
			desc, err := artifact.ReadDescriptor(context.Background(), s, prefix)
			if err != nil {
				t.Fatal(err)
			}
			if res.Warnings != 1 || len(desc.Warnings) != 1 || !strings.HasPrefix(desc.Warnings[0], "gone: disappeared") {
				t.Errorf("Result counts %d warnings, the descriptor says %q; want one that says gone disappeared", res.Warnings, desc.Warnings)
			}
		})
	}
}

func TestBackupLeavesOutAFileThatWasReplacedByALink(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret"), []byte("not part of the volume"), 0o644)
	tests := []struct{ name, target string }{
		{name: "to a file outside the volume", target: filepath.Join(outside, "secret")},
		{name: "to another file of the volume", target: "inside"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := t.TempDir()
			writeFile(t, filepath.Join(src, "inside"), []byte("part of the volume"), 0o644)
			writeFile(t, filepath.Join(src, "swapped"), []byte("a regular file"), 0o644)
			s, _ := newStore(t)

			res, err := Backup(context.Background(), s, prefix, BackupOptions{
				Source: src,
				afterStat: func(rel string) {
					if rel != "swapped" {
						return
					}
					if err := os.Remove(filepath.Join(src, rel)); err != nil {
						t.Error(err)
					}
					if err := os.Symlink(tt.target, filepath.Join(src, rel)); err != nil {
						t.Error(err)
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			if got, want := names(readArchive(t, s)), []string{"./", "inside"}; !slices.Equal(got, want) {
				t.Errorf("archive holds %q, want %q: nothing is read through a link", got, want)
			}
			if res.Warnings != 1 {
				t.Errorf("Result counts %d warnings, want one for the replaced file", res.Warnings)
			}
		})
	}
}

func TestBackupLeavesOutWhatItMayNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "open"), []byte("readable"), 0o644)
	writeFile(t, filepath.Join(src, "secret"), []byte("unreadable"), 0o000)
	writeFile(t, filepath.Join(src, "vault", "inside"), []byte("unreachable"), 0o644)
	if err := os.Chmod(filepath.Join(src, "vault"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(src, "vault"), 0o755) })
	s, _ := newStore(t)

	res, err := Backup(context.Background(), s, prefix, BackupOptions{Source: src})
	if err != nil {
		t.Fatal(err)
	}

	if got, want := names(readArchive(t, s)), []string{"./", "open"}; !slices.Equal(got, want) {
		t.Errorf("archive holds %q, want %q: no header for what cannot be read", got, want)
	}
	desc, err := artifact.ReadDescriptor(context.Background(), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"secret: cannot be read and is not in the archive: permission denied",
		"vault: cannot be read and is not in the archive: permission denied",
	}
	if res.Warnings != 2 || !slices.Equal(desc.Warnings, want) {
		t.Errorf("Result counts %d warnings, the descriptor says %q; want %q", res.Warnings, desc.Warnings, want)
	}
}

func TestBackupKeepsTheFirstWarningsAndCountsAll(t *testing.T) {
	src := t.TempDir()
	const files = layout.MaxWarnings + 7
	for i := range files {
		writeFile(t, filepath.Join(src, fmt.Sprintf("file-%03d", i)), []byte("data"), 0o644)
	}
	s, _ := newStore(t)

	res, err := Backup(context.Background(), s, prefix, BackupOptions{
		Source: src,
		afterStat: func(rel string) {
			if err := os.Remove(filepath.Join(src, rel)); err != nil {
				t.Error(err)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	desc, err := artifact.ReadDescriptor(context.Background(), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if res.Warnings != files || desc.WarningCount != files {
		t.Errorf("Result counts %d warnings and the descriptor %d, want %d", res.Warnings, desc.WarningCount, files)
	}
	if len(desc.Warnings) != layout.MaxWarnings || !strings.HasPrefix(desc.Warnings[0], "file-000: ") {
		t.Errorf("descriptor keeps %d warning texts starting with %q, want the first %d", len(desc.Warnings), desc.Warnings[:1], layout.MaxWarnings)
	}
}

func TestBackupLeavesOutADirectoryThatWasReplacedByALink(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret"), []byte("not part of the volume"), 0o644)
	tests := []struct{ name, target string }{
		{name: "to a directory outside the volume", target: outside},
		{name: "to another directory of the volume", target: "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := t.TempDir()
			writeFile(t, filepath.Join(src, "other", "inside"), []byte("part of the volume"), 0o644)
			writeFile(t, filepath.Join(src, "swapped", "file"), []byte("in the directory"), 0o644)
			s, _ := newStore(t)

			res, err := Backup(context.Background(), s, prefix, BackupOptions{
				Source: src,
				afterStat: func(rel string) {
					if rel != "swapped" {
						return
					}
					if err := os.RemoveAll(filepath.Join(src, rel)); err != nil {
						t.Error(err)
					}
					if err := os.Symlink(tt.target, filepath.Join(src, rel)); err != nil {
						t.Error(err)
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			if got, want := names(readArchive(t, s)), []string{"./", "other/", "other/inside"}; !slices.Equal(got, want) {
				t.Errorf("archive holds %q, want %q: no directory is entered through a link", got, want)
			}
			if res.Warnings != 1 {
				t.Errorf("Result counts %d warnings, want one for the replaced directory", res.Warnings)
			}
		})
	}
}

func TestBackupLinksOnlyToANameThatIsInTheArchive(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "a"), []byte("shared content"), 0o644)
	for _, name := range []string{"b", "c"} {
		if err := os.Link(filepath.Join(src, "a"), filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := newStore(t)

	// The first name of the file disappears before it is read.
	_, err := Backup(context.Background(), s, prefix, BackupOptions{
		Source: src,
		afterStat: func(rel string) {
			if rel == "a" {
				if err := os.Remove(filepath.Join(src, rel)); err != nil {
					t.Error(err)
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	entries := readArchive(t, s)
	if got, want := names(entries), []string{"./", "b", "c"}; !slices.Equal(got, want) {
		t.Fatalf("archive holds %q, want %q", got, want)
	}
	if b := find(t, entries, "b"); b.hdr.Typeflag != tar.TypeReg || string(b.data) != "shared content" {
		t.Errorf("b has the type %q and the content %q; want the file itself, as its first name in the archive", b.hdr.Typeflag, b.data)
	}
	if c := find(t, entries, "c").hdr; c.Typeflag != tar.TypeLink || c.Linkname != "b" {
		t.Errorf("c has the type %q and the target %q, want a link to b", c.Typeflag, c.Linkname)
	}
}
