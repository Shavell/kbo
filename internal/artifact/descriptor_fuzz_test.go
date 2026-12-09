package artifact

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// descriptorStore serves one descriptor and nothing else.
type descriptorStore struct {
	store.Store
	data []byte
}

func (d descriptorStore) Get(_ context.Context, key string) (io.ReadCloser, store.Object, error) {
	if !strings.HasSuffix(key, "/"+layout.DescriptorFile) {
		return nil, store.Object{}, store.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(d.data)), store.Object{Key: key, Size: int64(len(d.data))}, nil
}

// FuzzReadDescriptor feeds arbitrary descriptors to ReadDescriptor, which
// reads them from a storage: it must never panic, and what it accepts
// must hold what its readers rely on.
func FuzzReadDescriptor(f *testing.F) {
	chunk := `{"name":"data.tar.zst.00000","size":1,"sha256":"00"}`
	stream := func(name string) string {
		return `{"name":"` + name + `","chunks":[{"name":"` + name + `.00000","size":1,"sha256":"00"}],"bytes":1,"sha256":"00"}`
	}
	for _, seed := range []string{
		`{"formatVersion":1,"kind":"volume","chunks":[` + chunk + `]}`,
		`{"formatVersion":1,"kind":"volume","chunks":[` + chunk + `],"volume":{"namespace":"shop","claim":"data","files":` + stream("files.jsonl.zst") + `}}`,
		`{"formatVersion":2,"kind":"volume","chunks":[` + chunk + `],"volume":{"namespace":"shop","claim":"data","files":` + stream("files.jsonl.zst") +
			`,"incremental":{"parent":"b1","parentSha256":"00","parentFilesSha256":"00","depth":1,"deletions":` + stream("deletions.jsonl.zst") + `}}}`,
		`{"formatVersion":1,"volume":{"incremental":{"parent":"b1","depth":1}}}`,
		`{"formatVersion":2,"volume":{"files":{"chunks":[{"name":"../x"}]}}}`,
		`{"formatVersion":3}`,
		`{}`,
		`[`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		a, err := ReadDescriptor(context.Background(), descriptorStore{data: data}, "backups/b/volumes/shop/data")
		if err != nil {
			return
		}
		if a.FormatVersion < 1 || a.FormatVersion > layout.FormatVersion {
			t.Fatalf("a descriptor of format %d was accepted", a.FormatVersion)
		}
		chunks := a.Chunks
		if v := a.Volume; v != nil {
			if v.Files != nil {
				chunks = append(chunks, v.Files.Chunks...)
			}
			if inc := v.Incremental; inc != nil {
				switch {
				case a.FormatVersion < layout.IncrementalFormatVersion:
					t.Fatalf("an incremental copy of format %d was accepted", a.FormatVersion)
				case v.Files == nil || inc.Deletions == nil:
					t.Fatal("an incremental copy without file index or deletion list was accepted")
				case inc.Parent == "" || inc.Depth < 1 || v.Parent() != inc.Parent || v.Depth() != inc.Depth:
					t.Fatalf("an incremental copy with parent %q and depth %d was accepted", inc.Parent, inc.Depth)
				}
				chunks = append(chunks, inc.Deletions.Chunks...)
			}
		}
		for _, c := range chunks {
			if store.ValidateKey(c.Name) != nil || strings.Contains(c.Name, "/") {
				t.Fatalf("the chunk %q was accepted", c.Name)
			}
		}
	})
}
