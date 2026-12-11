package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/limit"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/storetest"
)

// fakeGateway stands in for a gateway: it records the requests it
// receives and answers each with the next of its canned answers, the last
// one again once they run out.
type fakeGateway struct {
	t       *testing.T
	ts      *httptest.Server
	mu      sync.Mutex
	got     []received
	answers []canned
}

// received is a request the fake gateway received, compared whole.
type received struct {
	Method        string
	Path          string
	Authorization string
	ContentType   string
	Body          string
	SHA256        string // the X-Kbo-Sha256 trailer
}

// canned is an answer of the fake gateway.
type canned struct {
	status int
	header map[string]string
	body   string
}

func newFakeGateway(t *testing.T, answers ...canned) *fakeGateway {
	t.Helper()
	f := &fakeGateway{t: t, answers: answers}
	f.ts = serveHTTP(t, f)
	return f
}

func (f *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return // the client broke off
	}
	f.mu.Lock()
	f.got = append(f.got, received{
		Method: r.Method, Path: r.URL.Path, Authorization: r.Header.Get("Authorization"),
		ContentType: r.Header.Get("Content-Type"), Body: string(body), SHA256: r.Trailer.Get(TrailerSHA256),
	})
	a := f.answers[min(len(f.got), len(f.answers))-1]
	f.mu.Unlock()
	for k, v := range a.header {
		w.Header().Set(k, v)
	}
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

// received returns the requests the fake gateway received.
func (f *fakeGateway) received() []received {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]received(nil), f.got...)
}

// client returns a client of the fake gateway with the token "the-token".
func (f *fakeGateway) client() *Client {
	f.t.Helper()
	c, err := NewClient(f.ts.URL, "the-token", nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(c.Close)
	return c
}

// jsonCanned is a canned JSON answer.
func jsonCanned(status int, body string) canned {
	return canned{status: status, header: map[string]string{"Content-Type": "application/json"}, body: body}
}

// modified is the modification time of the objects the fake gateway
// answers with.
var modified = time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC)

// putOf is what Put returns, compared whole.
type putOf struct {
	Object store.Object
	Err    failure
}

func TestClientPut(t *testing.T) {
	stored := jsonCanned(http.StatusOK, `{"key":"backups/b1/x","size":8,"modified":"2027-01-15T08:00:00Z","sha256":"`+theBodySHA256+`"}`)

	t.Run("an object", func(t *testing.T) {
		gw := newFakeGateway(t, stored)

		obj, err := gw.client().Put(t.Context(), "backups/b1/x", strings.NewReader("the body"))

		wantEqual(t, "Put", putOf{obj, failureOf(err)}, putOf{Object: store.Object{Key: "backups/b1/x", Size: 8, Modified: modified}})
		wantEqual(t, "received", gw.received(), []received{{
			Method: http.MethodPut, Path: "/v1/objects/backups/b1/x", Authorization: "Bearer the-token",
			ContentType: "application/octet-stream", Body: "the body", SHA256: theBodySHA256,
		}})
	})

	t.Run("a gateway that stored other bytes", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusOK, `{"key":"backups/b1/x","size":6,"modified":"2027-01-15T08:00:00Z","sha256":"`+sha256Hex("second")+`"}`))

		obj, err := gw.client().Put(t.Context(), "backups/b1/x", strings.NewReader("the body"))

		wantEqual(t, "Put", putOf{obj, failureOf(err)}, putOf{Err: failure{Message: "the gateway stored 6 bytes with SHA-256 " + sha256Hex("second") +
			", sent 8 bytes with " + theBodySHA256}})
	})

	t.Run("an answer that is not JSON", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusOK, body: "stored"})

		obj, err := gw.client().Put(t.Context(), "backups/b1/x", strings.NewReader("the body"))

		wantEqual(t, "Put", putOf{obj, failureOf(err)}, putOf{Err: failure{Message: "gateway answer: invalid character 's' looking for beginning of value"}})
	})

	t.Run("a refused upload", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusForbidden, `{"error":"the token does not allow this request","code":"forbidden"}`))

		obj, err := gw.client().Put(t.Context(), "backups/b1/x", strings.NewReader("the body"))

		wantEqual(t, "Put", putOf{obj, failureOf(err)}, putOf{Err: failure{"invalid token: the token does not allow this request", is("ErrToken")}})
	})

	t.Run("a source that fails", func(t *testing.T) {
		gw := newFakeGateway(t, stored)
		src := io.MultiReader(strings.NewReader("the b"), brokenReader{errors.New("the volume vanished")})

		obj, err := gw.client().Put(t.Context(), "backups/b1/x", src)

		wantEqual(t, "Put", putOf{obj, failureOf(err)}, putOf{Err: failure{Message: "the volume vanished"}})
	})

	t.Run("an invalid key", func(t *testing.T) {
		gw := newFakeGateway(t, stored)

		obj, err := gw.client().Put(t.Context(), "backups//x", strings.NewReader("the body"))

		wantEqual(t, "Put", putOf{obj, failureOf(err)}, putOf{Err: failure{`invalid object key: "backups//x": empty path segment`, is("ErrInvalidKey")}})
		wantEqual(t, "received", gw.received(), []received(nil))
	})

	t.Run("a stopped gateway", func(t *testing.T) {
		gw := newFakeGateway(t, stored)
		c := gw.client()
		gw.ts.Close()

		_, err := c.Put(t.Context(), "backups/b1/x", strings.NewReader("the body"))

		wantEqual(t, "Put", failureOf(err), failure{
			fmt.Sprintf(`storage unavailable: gateway: Put "%s/v1/objects/backups/b1/x": dial tcp %s: connect: connection refused`, gw.ts.URL, gw.ts.Listener.Addr()),
			is("ErrUnavailable"),
		})
	})
}

// getOf is what Get returns and the stream holds, compared whole.
type getOf struct {
	Body   string
	Object store.Object
	Err    failure
}

func TestClientGet(t *testing.T) {
	t.Run("an object", func(t *testing.T) {
		gw := newFakeGateway(t, canned{
			status: http.StatusOK,
			header: map[string]string{"Content-Length": "8", HeaderModified: "2027-01-15T08:00:00Z"},
			body:   "the body",
		})

		r, obj, err := gw.client().Get(t.Context(), "backups/b1/x")

		got := getOf{Object: obj, Err: failureOf(err)}
		if r != nil {
			data, _ := io.ReadAll(r)
			r.Close()
			got.Body = string(data)
		}
		wantEqual(t, "Get", got, getOf{Body: "the body", Object: store.Object{Key: "backups/b1/x", Size: 8, Modified: modified}})
		wantEqual(t, "received", gw.received(), []received{{
			Method: http.MethodGet, Path: "/v1/objects/backups/b1/x", Authorization: "Bearer the-token",
		}})
	})

	t.Run("a missing object", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusNotFound, `{"error":"backups/b1/x","code":"not_found"}`))

		r, obj, err := gw.client().Get(t.Context(), "backups/b1/x")

		wantEqual(t, "Get", getOf{Object: obj, Err: failureOf(err)}, getOf{Err: failure{"object not found: backups/b1/x", is("ErrNotFound")}})
		wantEqual(t, "the stream", r, io.ReadCloser(nil))
	})

	t.Run("an invalid key", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusOK})

		_, obj, err := gw.client().Get(t.Context(), "/backups")

		wantEqual(t, "Get", getOf{Object: obj, Err: failureOf(err)}, getOf{Err: failure{`invalid object key: "/backups": empty path segment`, is("ErrInvalidKey")}})
		wantEqual(t, "received", gw.received(), []received(nil))
	})
}

// statOf is what Stat returns, compared whole.
type statOf struct {
	Object store.Object
	Err    failure
}

func TestClientStat(t *testing.T) {
	t.Run("an object", func(t *testing.T) {
		gw := newFakeGateway(t, canned{
			status: http.StatusOK,
			header: map[string]string{"Content-Length": "8", HeaderModified: "2027-01-15T08:00:00Z"},
		})

		obj, err := gw.client().Stat(t.Context(), "backups/b1/x")

		wantEqual(t, "Stat", statOf{obj, failureOf(err)}, statOf{Object: store.Object{Key: "backups/b1/x", Size: 8, Modified: modified}})
		wantEqual(t, "received", gw.received(), []received{{
			Method: http.MethodHead, Path: "/v1/objects/backups/b1/x", Authorization: "Bearer the-token",
		}})
	})

	t.Run("a missing object", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusNotFound})

		obj, err := gw.client().Stat(t.Context(), "backups/b1/x")

		wantEqual(t, "Stat", statOf{obj, failureOf(err)}, statOf{Err: failure{"object not found: 404 Not Found", is("ErrNotFound")}})
	})

	t.Run("an invalid key", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusOK})

		obj, err := gw.client().Stat(t.Context(), "a/../b")

		wantEqual(t, "Stat", statOf{obj, failureOf(err)}, statOf{Err: failure{`invalid object key: "a/../b": path segment ".."`, is("ErrInvalidKey")}})
		wantEqual(t, "received", gw.received(), []received(nil))
	})
}

func TestClientDelete(t *testing.T) {
	t.Run("an object, 204", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusNoContent})

		err := gw.client().Delete(t.Context(), "backups/b1/x")

		wantEqual(t, "Delete", failureOf(err), failure{})
		wantEqual(t, "received", gw.received(), []received{{
			Method: http.MethodDelete, Path: "/v1/objects/backups/b1/x", Authorization: "Bearer the-token",
		}})
	})

	t.Run("an object, 200", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusOK})

		err := gw.client().Delete(t.Context(), "backups/b1/x")

		wantEqual(t, "Delete", failureOf(err), failure{})
	})

	t.Run("a refused delete", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusForbidden, `{"error":"storage is read-only","code":"read_only"}`))

		err := gw.client().Delete(t.Context(), "backups/b1/x")

		wantEqual(t, "Delete", failureOf(err), failure{"storage is read-only: storage is read-only", is("ErrReadOnly")})
	})

	t.Run("an invalid key", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusNoContent})

		err := gw.client().Delete(t.Context(), "")

		wantEqual(t, "Delete", failureOf(err), failure{"invalid object key: empty", is("ErrInvalidKey")})
		wantEqual(t, "received", gw.received(), []received(nil))
	})
}

// deletedOf is what DeletePrefix returns, compared whole.
type deletedOf struct {
	Deleted int
	Err     failure
}

func TestClientDeletePrefix(t *testing.T) {
	t.Run("a prefix", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusOK, `{"deleted":2}`))

		n, err := gw.client().DeletePrefix(t.Context(), "backups/b1")

		wantEqual(t, "DeletePrefix", deletedOf{n, failureOf(err)}, deletedOf{Deleted: 2})
		wantEqual(t, "received", gw.received(), []received{{
			Method: http.MethodDelete, Path: "/v1/tree/backups/b1", Authorization: "Bearer the-token",
		}})
	})

	t.Run("the root", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusOK, `{"deleted":2}`))

		n, err := gw.client().DeletePrefix(t.Context(), "")

		wantEqual(t, "DeletePrefix", deletedOf{n, failureOf(err)}, deletedOf{Err: failure{
			"invalid object key: refusing to delete the whole storage", is("ErrInvalidKey"),
		}})
		wantEqual(t, "received", gw.received(), []received(nil))
	})

	t.Run("an invalid prefix", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusOK, `{"deleted":2}`))

		n, err := gw.client().DeletePrefix(t.Context(), "backups/")

		wantEqual(t, "DeletePrefix", deletedOf{n, failureOf(err)}, deletedOf{Err: failure{
			`invalid object key: "backups/": empty path segment`, is("ErrInvalidKey"),
		}})
		wantEqual(t, "received", gw.received(), []received(nil))
	})
}

// listingOf is what List returns, compared whole.
type listingOf struct {
	Listing store.Listing
	Err     failure
}

func TestClientList(t *testing.T) {
	t.Run("a prefix", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusOK,
			`{"objects":[{"key":"backups/b1/kbo-backup.json","size":5,"modified":"2027-01-15T08:00:00Z"}],"prefixes":["backups/b1/etcd"]}`))

		l, err := gw.client().List(t.Context(), "backups/b1")

		wantEqual(t, "List", listingOf{l, failureOf(err)}, listingOf{Listing: store.Listing{
			Objects:  []store.Object{{Key: "backups/b1/kbo-backup.json", Size: 5, Modified: modified}},
			Prefixes: []string{"backups/b1/etcd"},
		}})
		wantEqual(t, "received", gw.received(), []received{{Method: http.MethodGet, Path: "/v1/list/backups/b1", Authorization: "Bearer the-token"}})
	})

	t.Run("the root, empty", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusOK, `{"objects":[],"prefixes":[]}`))

		l, err := gw.client().List(t.Context(), "")

		wantEqual(t, "List", listingOf{l, failureOf(err)}, listingOf{})
		wantEqual(t, "received", gw.received(), []received{{Method: http.MethodGet, Path: "/v1/list/", Authorization: "Bearer the-token"}})
	})

	t.Run("an invalid prefix", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusOK, `{"objects":[],"prefixes":[]}`))

		l, err := gw.client().List(t.Context(), "..")

		wantEqual(t, "List", listingOf{l, failureOf(err)}, listingOf{Err: failure{`invalid object key: "..": path segment ".."`, is("ErrInvalidKey")}})
		wantEqual(t, "received", gw.received(), []received(nil))
	})
}

// statusOf is what Status returns, compared whole.
type statusOf struct {
	Readiness Readiness
	Err       failure
}

func TestClientStatus(t *testing.T) {
	t.Run("a ready gateway", func(t *testing.T) {
		gw := newFakeGateway(t, jsonCanned(http.StatusOK, `{"ready":true,"checked":"2027-01-15T08:00:00Z","readOnly":true}`))

		r, err := gw.client().Status(t.Context())

		wantEqual(t, "Status", statusOf{r, failureOf(err)}, statusOf{Readiness: Readiness{Ready: true, Checked: modified, ReadOnly: true}})
		wantEqual(t, "received", gw.received(), []received{{Method: http.MethodGet, Path: "/v1/status", Authorization: "Bearer the-token"}})
	})

	t.Run("an answer that is not JSON", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusOK, body: "ready"})

		r, err := gw.client().Status(t.Context())

		wantEqual(t, "Status", statusOf{r, failureOf(err)}, statusOf{Err: failure{Message: "gateway answer: invalid character 'r' looking for beginning of value"}})
	})
}

func TestClientWaitReady(t *testing.T) {
	readyz := received{Method: http.MethodGet, Path: "/readyz", Authorization: "Bearer the-token"}

	t.Run("a ready gateway", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusOK, body: "ready\n"})

		err := gw.client().WaitReady(t.Context(), 10*time.Second, time.Millisecond)

		wantEqual(t, "WaitReady", failureOf(err), failure{})
		wantEqual(t, "received", gw.received(), []received{readyz})
	})

	t.Run("a gateway that is ready at the third question", func(t *testing.T) {
		notReady := canned{status: http.StatusServiceUnavailable, body: "not ready\n"}
		gw := newFakeGateway(t, notReady, notReady, canned{status: http.StatusOK, body: "ready\n"})

		err := gw.client().WaitReady(t.Context(), 10*time.Second, time.Millisecond)

		wantEqual(t, "WaitReady", failureOf(err), failure{})
		wantEqual(t, "received", gw.received(), []received{readyz, readyz, readyz})
	})
}

func TestClientReady(t *testing.T) {
	t.Run("a gateway that is not ready", func(t *testing.T) {
		gw := newFakeGateway(t, canned{status: http.StatusServiceUnavailable, body: "not ready\n"})

		err := gw.client().ready(t.Context())

		wantEqual(t, "ready", failureOf(err), failure{"storage unavailable: gateway: 503 Service Unavailable", is("ErrUnavailable")})
	})
}

func TestPollReady(t *testing.T) {
	notReady := fmt.Errorf("%w: gateway: 503 Service Unavailable", store.ErrUnavailable)

	// polled is what pollReady returns and how often it asked, compared whole.
	type polled struct {
		Err   failure
		Calls int
	}

	t.Run("ready at the first question", func(t *testing.T) {
		calls := 0

		err := pollReady(t.Context(), time.Hour, time.Hour, func(context.Context) error { calls++; return nil })

		wantEqual(t, "pollReady", polled{failureOf(err), calls}, polled{Calls: 1})
	})

	t.Run("ready at the third question", func(t *testing.T) {
		calls := 0

		err := pollReady(t.Context(), time.Hour, 0, func(context.Context) error {
			calls++
			if calls < 3 {
				return notReady
			}
			return nil
		})

		wantEqual(t, "pollReady", polled{failureOf(err), calls}, polled{Calls: 3})
	})

	t.Run("never ready", func(t *testing.T) {
		calls := 0

		err := pollReady(t.Context(), time.Millisecond, time.Hour, func(context.Context) error { calls++; return notReady })

		wantEqual(t, "pollReady", polled{failureOf(err), calls}, polled{
			Err:   failure{"the storage gateway is not ready after 1ms: storage unavailable: gateway: 503 Service Unavailable", is("ErrUnavailable")},
			Calls: 1,
		})
	})

	t.Run("a context that ends first", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0

		err := pollReady(ctx, time.Hour, time.Hour, func(context.Context) error { calls++; cancel(); return notReady })

		wantEqual(t, "pollReady", polled{failureOf(err), calls}, polled{
			Err:   failure{"the storage gateway is not ready after 1h0m0s: storage unavailable: gateway: 503 Service Unavailable", is("ErrUnavailable")},
			Calls: 1,
		})
	})
}

func TestHashingBody(t *testing.T) {
	// hashed is what reading a hashingBody gives and leaves, compared whole.
	type hashed struct {
		Read    string
		ReadErr string
		Sent    int64
		Trailer string
		Err     string
	}
	read := func(t *testing.T, src io.Reader) hashed {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://gateway/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Trailer = http.Header{TrailerSHA256: nil}
		b := &hashingBody{r: src, hash: sha256.New(), req: req}
		data, err := io.ReadAll(b)
		return hashed{Read: string(data), ReadErr: errorText(err), Sent: b.n, Trailer: req.Trailer.Get(TrailerSHA256), Err: errorText(b.err)}
	}

	t.Run("a source read to its end", func(t *testing.T) {
		got := read(t, strings.NewReader("the body"))

		wantEqual(t, "hashingBody", got, hashed{Read: "the body", Sent: 8, Trailer: theBodySHA256})
	})

	t.Run("a source that fails", func(t *testing.T) {
		got := read(t, io.MultiReader(strings.NewReader("the b"), brokenReader{errors.New("the volume vanished")}))

		wantEqual(t, "hashingBody", got, hashed{Read: "the b", ReadErr: "the volume vanished", Sent: 5, Err: "the volume vanished"})
	})
}

func TestNewClient(t *testing.T) {
	// made is what NewClient returns, compared whole.
	type made struct {
		Base       string
		TLS        bool
		MinVersion uint16
		Err        string
	}
	for _, tc := range []struct {
		name string
		url  string
		ca   []byte
		want made
	}{
		{"an https URL with the gateway's certificate", "https://kbo-gateway.kbo-system.svc:8443", []byte(anotherCertificate),
			made{Base: "https://kbo-gateway.kbo-system.svc:8443", TLS: true, MinVersion: tls.VersionTLS13}},
		{"an https URL without a certificate", "https://kbo-gateway.kbo-system.svc:8443", nil,
			made{Err: "gateway certificate: no PEM certificate found"}},
		{"an http URL without a certificate", "http://127.0.0.1:8080", nil, made{Base: "http://127.0.0.1:8080"}},
		{"a URL of another scheme", "ftp://kbo-gateway", nil, made{Err: `gateway URL "ftp://kbo-gateway": want http(s)://host[:port]`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient(tc.url, "the-token", tc.ca)

			got := made{Err: errorText(err)}
			if c != nil {
				defer c.Close()
				got.Base = c.base
				if cfg := c.hc.Transport.(*http.Transport).TLSClientConfig; cfg != nil {
					got.TLS, got.MinVersion = cfg.RootCAs != nil, cfg.MinVersion
				}
			}
			wantEqual(t, "NewClient", got, tc.want)
		})
	}
}

func TestBaseURLOf(t *testing.T) {
	// based is what baseURLOf returns, compared whole.
	type based struct {
		Base string
		Err  string
	}
	for _, tc := range []struct {
		name string
		url  string
		want based
	}{
		{"an https URL with a port", "https://kbo-gateway.kbo-system.svc:8443", based{Base: "https://kbo-gateway.kbo-system.svc:8443"}},
		{"an http URL", "http://127.0.0.1:8080", based{Base: "http://127.0.0.1:8080"}},
		{"a trailing slash", "https://gateway:8443/", based{Base: "https://gateway:8443"}},
		{"a path", "https://gateway/kbo/", based{Base: "https://gateway/kbo"}},
		{"a query and a fragment", "https://gateway:8443/?a=b#c", based{Base: "https://gateway:8443"}},
		{"a scheme in upper case", "HTTPS://gateway", based{Base: "https://gateway"}},
		{"another scheme", "ftp://gateway", based{Err: `gateway URL "ftp://gateway": want http(s)://host[:port]`}},
		{"no host", "https://", based{Err: `gateway URL "https://": want http(s)://host[:port]`}},
		{"no scheme", "gateway:8443", based{Err: `gateway URL "gateway:8443": want http(s)://host[:port]`}},
		{"an empty URL", "", based{Err: `gateway URL "": want http(s)://host[:port]`}},
		{"a URL that does not parse", "https://[::1", based{Err: `gateway URL: parse "https://[::1": missing ']' in host`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := baseURLOf(tc.url)
			wantEqual(t, "baseURLOf", based{base, errorText(err)}, tc.want)
		})
	}
}

func TestCheckStored(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result PutResult
		want   string
	}{
		{"the size and the checksum that were sent", PutResult{Size: 8, SHA256: theBodySHA256}, ""},
		{"the checksum in upper case", PutResult{Size: 8, SHA256: strings.ToUpper(theBodySHA256)}, ""},
		{"another size", PutResult{Size: 7, SHA256: theBodySHA256},
			"the gateway stored 7 bytes with SHA-256 " + theBodySHA256 + ", sent 8 bytes with " + theBodySHA256},
		{"another checksum", PutResult{Size: 8, SHA256: sha256Hex("the bodY")},
			"the gateway stored 8 bytes with SHA-256 " + sha256Hex("the bodY") + ", sent 8 bytes with " + theBodySHA256},
		{"an empty answer", PutResult{}, "the gateway stored 0 bytes with SHA-256 , sent 8 bytes with " + theBodySHA256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantEqual(t, "checkStored", errorText(checkStored(tc.result, 8, theBodySHA256)), tc.want)
		})
	}
}

func TestObjectOf(t *testing.T) {
	for _, tc := range []struct {
		name     string
		length   int64
		modified string
		want     store.Object
	}{
		{"a length and a modification time", 8, "2027-01-15T08:00:00Z", store.Object{Key: "a/b", Size: 8, Modified: modified}},
		{"a modification time with nanoseconds", 8, "2027-01-15T08:00:00.000000001Z",
			store.Object{Key: "a/b", Size: 8, Modified: modified.Add(time.Nanosecond)}},
		{"no modification time", 8, "", store.Object{Key: "a/b", Size: 8}},
		{"a modification time that is not RFC 3339", 8, "Fri, 15 Jan 2027 08:00:00 GMT", store.Object{Key: "a/b", Size: 8}},
		{"no length", -1, "2027-01-15T08:00:00Z", store.Object{Key: "a/b", Size: -1, Modified: modified}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{ContentLength: tc.length, Header: http.Header{}}
			if tc.modified != "" {
				resp.Header.Set(HeaderModified, tc.modified)
			}
			wantEqual(t, "objectOf", objectOf("a/b", resp), tc.want)
		})
	}
}

func TestTransportError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want failure
	}{
		{"a refused connection", errors.New("dial tcp 127.0.0.1:8443: connect: connection refused"),
			failure{"storage unavailable: gateway: dial tcp 127.0.0.1:8443: connect: connection refused", is("ErrUnavailable")}},
		{"a cancelled request", fmt.Errorf("Get /readyz: %w", context.Canceled),
			failure{"Get /readyz: context canceled", is("context.Canceled")}},
		{"a request past its deadline", fmt.Errorf("Get /readyz: %w", context.DeadlineExceeded),
			failure{"Get /readyz: context deadline exceeded", is("context.DeadlineExceeded")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantEqual(t, "transportError", failureOf(transportError(tc.err)), tc.want)
		})
	}
}

// The client trusts only the certificate it was given.
func TestClientTLS(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("the gateway's own certificate", func(t *testing.T) {
		c, err := NewClient(gw.url, adminToken, gw.ca)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		l, err := c.List(t.Context(), "tls-own")

		wantEqual(t, "List", listingOf{l, failureOf(err)}, listingOf{})
	})

	t.Run("another certificate", func(t *testing.T) {
		c, err := NewClient(gw.url, adminToken, []byte(anotherCertificate))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		l, err := c.List(t.Context(), "tls-other")

		wantEqual(t, "List", listingOf{l, failureOf(err)}, listingOf{Err: failure{
			fmt.Sprintf(`storage unavailable: gateway: Get "%s/v1/list/tls-other": tls: failed to verify certificate: `+
				`x509: certificate signed by unknown authority`, gw.url),
			is("ErrUnavailable"),
		}})
	})
}

// With DialAddress the client connects to that address, but still checks
// the certificate against the name of its URL: the operator asks a
// gateway's pod directly while the Service has no ready endpoint.
func TestClientDialAddress(t *testing.T) {
	gw := startGateway(t, nil)
	address := strings.TrimPrefix(gw.url, "https://")

	t.Run("a name the certificate holds", func(t *testing.T) {
		// Nothing listens at port 1: the request reaches the gateway only
		// through the address.
		c, err := NewClient("https://localhost:1", adminToken, gw.ca, DialAddress(address))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		r, err := c.Status(t.Context())

		wantEqual(t, "Status", statusOf{r, failureOf(err)}, statusOf{Readiness: Readiness{Message: "the storage was not probed yet"}})
	})

	t.Run("a name the certificate does not hold", func(t *testing.T) {
		c, err := NewClient("https://kbo-gateway-s3.kbo-system.svc:8443", adminToken, gw.ca, DialAddress(address))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		_, err = c.Status(t.Context())

		if err == nil || !strings.Contains(err.Error(), "certificate is valid for localhost, not kbo-gateway-s3.kbo-system.svc") {
			t.Fatalf("Status = %v, want a certificate that does not match the name", err)
		}
	})
}

// The options combine: a client that dials an address of its own also
// moves object bodies at the rate of its limiter, both ways.
func TestClientDialAddressWithALimit(t *testing.T) {
	gw := startGateway(t, nil)
	const rate, size = 1 << 20, 512 << 10
	clock := &limitClock{now: testNow}
	l := limit.NewWithClock(rate, clock)
	c, err := NewClient("https://localhost:1", adminToken, gw.ca, DialAddress(strings.TrimPrefix(gw.url, "https://")), WithLimit(l))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	data := randomBytes(t, size)

	if _, err := c.Put(t.Context(), "dialled/x", bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	// The bucket starts with a piece in it.
	if took, want := clock.Now().Sub(testNow), time.Duration(float64(size-l.Piece())/rate*float64(time.Second)); took < want {
		t.Fatalf("the upload took %v on the limiter's clock, want %v", took, want)
	}
	start := clock.Now()
	rc, _, err := c.Get(t.Context(), "dialled/x")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d bytes (%v), want the %d stored", len(got), err, len(data))
	}
	if took, want := clock.Now().Sub(start), time.Duration(float64(size)/rate*float64(time.Second)); took < want {
		t.Fatalf("the download took %v on the limiter's clock, want %v", took, want)
	}
}

// The client and a gateway on a file store behave like any store.
func TestClientConformsToTheStoreContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		gw := startGateway(t, nil)
		c, err := NewClient(gw.url, adminToken, gw.ca)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c
	}, storetest.Options{})
}

// anotherCertificate is a self-signed certificate no server in these
// tests uses.
const anotherCertificate = `-----BEGIN CERTIFICATE-----
MIIBhTCCASugAwIBAgIQIRi6zePL6mKjOipn+dNuaTAKBggqhkjOPQQDAjASMRAw
DgYDVQQKEwdBY21lIENvMB4XDTE3MTAyMDE5NDMwNloXDTE4MTAyMDE5NDMwNlow
EjEQMA4GA1UEChMHQWNtZSBDbzBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABD0d
7VNhbWvZLWPuj/RtHFjvtJBEwOkhbN/BnnE8rnZR8+sbwnc/KhCk3FhnpHZnQz7B
5aETbbIgmuvewdjvSBSjYzBhMA4GA1UdDwEB/wQEAwICpDATBgNVHSUEDDAKBggr
BgEFBQcDATAPBgNVHRMBAf8EBTADAQH/MCkGA1UdEQQiMCCCDmxvY2FsaG9zdDo1
NDUzgg4xMjcuMC4wLjE6NTQ1MzAKBggqhkjOPQQDAgNIADBFAiEA2zpJEPQyz6/l
Wf86aX6PepsntZv2GYlA5UpabfT2EZICICpJ5h/iI+i341gBmLiAFQOyTDT+/wQc
6MF9+Yw1Yy0t
-----END CERTIFICATE-----
`
