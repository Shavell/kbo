package s3

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// pendingUpload is a multipart upload the fake server knows.
type pendingUpload struct {
	Key       string
	UploadID  string
	Initiated time.Time
}

// uploadServer is a fake S3 server with an empty bucket "kbo" and some
// pending multipart uploads. It records the uploads that were aborted.
type uploadServer struct {
	mu      sync.Mutex
	uploads []pendingUpload
	aborted []string
	// deny refuses to list uploads, as for credentials without
	// s3:ListBucketMultipartUploads.
	deny bool
}

func (f *uploadServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	key := strings.TrimPrefix(r.URL.Path, "/kbo/")
	switch {
	case r.Method == http.MethodGet && q.Has("uploads") && f.deny:
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
	case r.Method == http.MethodGet && q.Has("uploads"):
		type upload struct {
			Key       string
			UploadID  string `xml:"UploadId"`
			Initiated string
		}
		result := struct {
			XMLName     xml.Name `xml:"ListMultipartUploadsResult"`
			Bucket      string
			IsTruncated bool
			Upload      []upload
		}{Bucket: "kbo"}
		for _, u := range f.uploads {
			if strings.HasPrefix(u.Key, q.Get("prefix")) {
				result.Upload = append(result.Upload, upload{u.Key, u.UploadID, u.Initiated.UTC().Format(time.RFC3339)})
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(result)
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<ListBucketResult><Name>kbo</Name><IsTruncated>false</IsTruncated><KeyCount>0</KeyCount></ListBucketResult>`))
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.aborted = append(f.aborted, key)
		f.uploads = slices.DeleteFunc(f.uploads, func(u pendingUpload) bool { return u.UploadID == q.Get("uploadId") })
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected request "+r.Method+" "+r.URL.String(), http.StatusNotImplemented)
	}
}

func newUploadStore(t *testing.T, uploads ...pendingUpload) (*Store, *uploadServer) {
	t.Helper()
	fake := &uploadServer{uploads: uploads}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	cfg := validConfig()
	cfg.Endpoint, cfg.Bucket, cfg.Prefix, cfg.AddressingStyle = server.URL, "kbo", "chaos", AddressingPath
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s, fake
}

// The writer of a chunk died (its gateway was killed) or could not reach
// the server to abort its upload: deleting the backup's directory, or a
// retry that clears it, must not leave the upload's parts behind.
func TestDeletePrefixAbortsPendingUploadsBelowIt(t *testing.T) {
	now := time.Now()
	s, fake := newUploadStore(t,
		pendingUpload{"chaos/backups/b1/volumes/app/data/data.tar.zst.00000", "u1", now},
		pendingUpload{"chaos/backups/b10/etcd/snapshot.db.zst.00000", "u2", now},
		pendingUpload{"chaos/backups/b2/etcd/snapshot.db.zst.00000", "u3", now},
	)
	if _, err := s.DeletePrefix(context.Background(), "backups/b1"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"chaos/backups/b1/volumes/app/data/data.tar.zst.00000"}; !slices.Equal(fake.aborted, want) {
		t.Fatalf("aborted %v, want %v: only the uploads below backups/b1/", fake.aborted, want)
	}
}

func TestSweepUploadsAbortsOnlyOldUploadsOfTheStore(t *testing.T) {
	now := time.Now()
	s, fake := newUploadStore(t,
		pendingUpload{"chaos/backups/b1/etcd/snapshot.db.zst.00000", "old", now.Add(-48 * time.Hour)},
		pendingUpload{"chaos/backups/b2/etcd/snapshot.db.zst.00000", "fresh", now.Add(-time.Minute)},
		pendingUpload{"other/backups/b1/etcd/snapshot.db.zst.00000", "foreign", now.Add(-48 * time.Hour)},
	)
	n, err := s.SweepUploads(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"chaos/backups/b1/etcd/snapshot.db.zst.00000"}; n != 1 || !slices.Equal(fake.aborted, want) {
		t.Fatalf("swept %d: %v, want %v: an upload in progress and another prefix's stay", n, fake.aborted, want)
	}
}

func TestDeletePrefixWithoutPermissionToListUploads(t *testing.T) {
	s, fake := newUploadStore(t, pendingUpload{"chaos/backups/b1/etcd/snapshot.db.zst.00000", "u1", time.Now()})
	fake.deny = true
	if _, err := s.DeletePrefix(context.Background(), "backups/b1"); err != nil {
		t.Fatalf("DeletePrefix failed where uploads cannot be listed: %v", err)
	}
	if n, err := s.SweepUploads(context.Background(), 0); err != nil || n != 0 {
		t.Fatalf("SweepUploads = %d, %v, want nothing swept and no error", n, err)
	}
}
