package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/store"
)

// Route tests: each starts a gateway as the gateway command runs it and
// talks to it over HTTPS only. Each example works on keys of its own.

// GET /healthz
func TestHealthz(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("200: without a token", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/healthz"})

		wantEqual(t, "answer", got, textAnswer(http.StatusOK, "ok\n"))
		wantEqual(t, "log", gw.log.lines(), []logLine(nil))
	})
}

// GET /readyz. Readiness belongs to the whole gateway, so each example
// starts one of its own.
func TestReadyz(t *testing.T) {
	t.Run("503: before the first probe", func(t *testing.T) {
		gw := startGateway(t, nil)

		got := gw.send(t, request{method: http.MethodGet, path: "/readyz"})

		wantEqual(t, "answer", got, textAnswer(http.StatusServiceUnavailable, "not ready\n"))
	})

	t.Run("200: after a good probe", func(t *testing.T) {
		gw := startGateway(t, nil)
		gw.probe(t)

		got := gw.send(t, request{method: http.MethodGet, path: "/readyz"})

		wantEqual(t, "answer", got, textAnswer(http.StatusOK, "ready\n"))
		wantEqual(t, "log", gw.log.lines(), []logLine{{Level: slog.LevelInfo, Message: "storage probe succeeded"}})
	})

	t.Run("503: a good probe more than three probe intervals ago", func(t *testing.T) {
		gw := startGateway(t, func(s *Server) { s.ProbeInterval = time.Minute })
		gw.probe(t)
		gw.clock.set(testNow.Add(3*time.Minute + time.Second))

		got := gw.send(t, request{method: http.MethodGet, path: "/readyz"})

		wantEqual(t, "answer", got, textAnswer(http.StatusServiceUnavailable, "not ready\n"))
	})
}

// GET /v1/status
func TestStatus(t *testing.T) {
	gw := startGateway(t, nil)
	gw.probe(t)

	t.Run("200: an admin token without a prefix", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/status", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, jsonAnswer(http.StatusOK, `{"ready":true,"checked":"2027-01-15T08:00:00Z"}`+"\n"))
	})

	t.Run("401: no token", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/status"})

		wantEqual(t, "answer", got, noTokenAnswer)
	})

	t.Run("403: an admin token with a prefix", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodGet, path: "/v1/status", authorization: "Bearer " + token(t, AccessAdmin, "backups/b1"),
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
	})

	t.Run("405: POST", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodPost, path: "/v1/status", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, errorAnswer(http.StatusMethodNotAllowed, CodeBadRequest, "method not allowed").with("Allow", "GET"))
	})
}

// PUT /v1/objects/<key>
func TestPutObject(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("200: a write token below its prefix", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/put-200/data/chunk.00000",
			authorization: "Bearer " + token(t, AccessWrite, "put-200/data"),
			body:          strings.NewReader("the body"), sha256: theBodySHA256,
		})

		wantEqual(t, "answer", got, jsonAnswer(http.StatusOK,
			`{"key":"put-200/data/chunk.00000","size":8,"modified":"`+aTime+`","sha256":"`+theBodySHA256+`"}`+"\n"))
		wantEqual(t, "read back", gw.get(t, "put-200/data/chunk.00000"), objectAnswer("the body"))
	})

	t.Run("400: an invalid key", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/put-400//x", authorization: "Bearer " + adminToken,
			body: strings.NewReader("the body"), sha256: theBodySHA256,
		})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeInvalidKey, `invalid object key: "put-400//x": empty path segment`))
	})

	t.Run("400: no checksum trailer", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/put-no-trailer/x", authorization: "Bearer " + adminToken,
			body: strings.NewReader("the body"),
		})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeBadRequest, "the request carries no X-Kbo-Sha256 trailer"))
		wantEqual(t, "read back", gw.get(t, "put-no-trailer/x"), notFound("put-no-trailer/x"))
	})

	t.Run("422: a checksum that does not match the body", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/put-422/x", authorization: "Bearer " + adminToken,
			body: strings.NewReader("the body"), sha256: strings.Repeat("0", 64),
		})

		wantEqual(t, "answer", got, errorAnswer(http.StatusUnprocessableEntity, CodeChecksum, "the body does not match the X-Kbo-Sha256 trailer"))
		wantEqual(t, "read back", gw.get(t, "put-422/x"), notFound("put-422/x"))
	})

	t.Run("401: no token", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/put-401/x", body: strings.NewReader("the body"), sha256: theBodySHA256,
		})

		wantEqual(t, "answer", got, noTokenAnswer)
		wantEqual(t, "read back", gw.get(t, "put-401/x"), notFound("put-401/x"))
	})

	t.Run("401: an expired token", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/put-expired/x", authorization: "Bearer " + adminTokenUntilNow,
			body: strings.NewReader("the body"), sha256: theBodySHA256,
		})

		wantEqual(t, "answer", got, errorAnswer(http.StatusUnauthorized, CodeUnauthorized, "invalid token: expired"))
		wantEqual(t, "read back", gw.get(t, "put-expired/x"), notFound("put-expired/x"))
	})

	t.Run("403: a read token below its prefix", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/put-read/x", authorization: "Bearer " + token(t, AccessRead, "put-read"),
			body: strings.NewReader("the body"), sha256: theBodySHA256,
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
		wantEqual(t, "read back", gw.get(t, "put-read/x"), notFound("put-read/x"))
	})

	t.Run("403: a write token for another prefix", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/put-outside/x", authorization: "Bearer " + token(t, AccessWrite, "put-elsewhere"),
			body: strings.NewReader("the body"), sha256: theBodySHA256,
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
		wantEqual(t, "read back", gw.get(t, "put-outside/x"), notFound("put-outside/x"))
	})
}

// GET /v1/objects/<key>
func TestGetObject(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("200: a read token below its prefix", func(t *testing.T) {
		gw.put(t, "get-200/x", "the body")

		got := gw.send(t, request{
			method: http.MethodGet, path: "/v1/objects/get-200/x", authorization: "Bearer " + token(t, AccessRead, "get-200"),
		})

		wantEqual(t, "answer", got, objectAnswer("the body"))
		wantEqual(t, "log", requestLines(gw.log, http.MethodGet, "/v1/objects/get-200/x"), []logLine{
			requestLine(http.MethodGet, "/v1/objects/get-200/x", http.StatusOK, 8, "test"),
		})
	})

	t.Run("404: a missing object", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/get-404/x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, notFound("get-404/x"))
	})

	t.Run("400: an invalid key", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/get-400//x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeInvalidKey, `invalid object key: "get-400//x": empty path segment`))
	})

	t.Run("401: no token", func(t *testing.T) {
		gw.put(t, "get-401/x", "the body")

		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/get-401/x"})

		wantEqual(t, "answer", got, noTokenAnswer)
	})

	t.Run("401: a read token of a reader key the gateway does not have", func(t *testing.T) {
		gw.put(t, "backups/b1/get-reader", "the body")

		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/backups/b1/get-reader", authorization: "Bearer " + readerRead})

		wantEqual(t, "answer", got, errorAnswer(http.StatusUnauthorized, CodeUnauthorized, "invalid token"))
	})

	t.Run("403: a write token below its prefix", func(t *testing.T) {
		gw.put(t, "get-write/x", "the body")

		got := gw.send(t, request{
			method: http.MethodGet, path: "/v1/objects/get-write/x", authorization: "Bearer " + token(t, AccessWrite, "get-write"),
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
	})

	t.Run("403: a read token for another prefix", func(t *testing.T) {
		gw.put(t, "get-outside/x", "the body")

		got := gw.send(t, request{
			method: http.MethodGet, path: "/v1/objects/get-outside/x", authorization: "Bearer " + token(t, AccessRead, "get-elsewhere"),
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
	})
}

// requestLine is the log line of a request.
func requestLine(method, path string, status, sent int, subject string) logLine {
	return logLine{Level: slog.LevelInfo, Message: "request", Attrs: map[string]string{
		"method": method, "path": path, "status": strconv.Itoa(status), "sent": strconv.Itoa(sent), "subject": subject, "duration": aDuration,
	}}
}

// aDuration is the shape of a duration a test cannot know.
const aDuration = "<duration>"

var duration = regexp.MustCompile(`^\d+(ms|s)$`)

// requestLines returns the log lines of the requests with method for
// path, their durations replaced by their shape.
func requestLines(log *logRecorder, method, path string) []logLine {
	var out []logLine
	for _, line := range log.lines() {
		if line.Message != "request" || line.Attrs["method"] != method || line.Attrs["path"] != path {
			continue
		}
		if duration.MatchString(line.Attrs["duration"]) {
			line.Attrs["duration"] = aDuration
		}
		out = append(out, line)
	}
	return out
}

// HEAD /v1/objects/<key>
func TestHeadObject(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("200: a read token below its prefix", func(t *testing.T) {
		gw.put(t, "head-200/x", "the body")

		got := gw.send(t, request{
			method: http.MethodHead, path: "/v1/objects/head-200/x", authorization: "Bearer " + token(t, AccessRead, "head-200"),
		})

		want := objectAnswer("the body")
		want.Body = ""
		wantEqual(t, "answer", got, want)
	})

	t.Run("404: a missing object", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodHead, path: "/v1/objects/head-404/x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, answer{Status: http.StatusNotFound, Header: map[string]string{"Content-Type": "application/json"}})
	})

	t.Run("401: no token", func(t *testing.T) {
		gw.put(t, "head-401/x", "the body")

		got := gw.send(t, request{method: http.MethodHead, path: "/v1/objects/head-401/x"})

		wantEqual(t, "answer", got, answer{Status: http.StatusUnauthorized, Header: map[string]string{"Content-Type": "application/json"}})
	})

	t.Run("403: a write token below its prefix", func(t *testing.T) {
		gw.put(t, "head-write/x", "the body")

		got := gw.send(t, request{
			method: http.MethodHead, path: "/v1/objects/head-write/x", authorization: "Bearer " + token(t, AccessWrite, "head-write"),
		})

		wantEqual(t, "answer", got, answer{Status: http.StatusForbidden, Header: map[string]string{"Content-Type": "application/json"}})
	})

	t.Run("403: a read token for another prefix", func(t *testing.T) {
		gw.put(t, "head-outside/x", "the body")

		got := gw.send(t, request{
			method: http.MethodHead, path: "/v1/objects/head-outside/x", authorization: "Bearer " + token(t, AccessRead, "head-elsewhere"),
		})

		wantEqual(t, "answer", got, answer{Status: http.StatusForbidden, Header: map[string]string{"Content-Type": "application/json"}})
	})
}

// DELETE /v1/objects/<key>
func TestDeleteObject(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("204: an admin token below its prefix", func(t *testing.T) {
		gw.put(t, "delete-204/x", "the body")

		got := gw.send(t, request{
			method: http.MethodDelete, path: "/v1/objects/delete-204/x", authorization: "Bearer " + token(t, AccessAdmin, "delete-204"),
		})

		wantEqual(t, "answer", got, answer{Status: http.StatusNoContent})
		wantEqual(t, "read back", gw.get(t, "delete-204/x"), notFound("delete-204/x"))
	})

	t.Run("401: no token", func(t *testing.T) {
		gw.put(t, "delete-401/x", "the body")

		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/objects/delete-401/x"})

		wantEqual(t, "answer", got, noTokenAnswer)
		wantEqual(t, "read back", gw.get(t, "delete-401/x"), objectAnswer("the body"))
	})

	t.Run("403: a write token below its prefix", func(t *testing.T) {
		gw.put(t, "delete-write/x", "the body")

		got := gw.send(t, request{
			method: http.MethodDelete, path: "/v1/objects/delete-write/x", authorization: "Bearer " + token(t, AccessWrite, "delete-write"),
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
		wantEqual(t, "read back", gw.get(t, "delete-write/x"), objectAnswer("the body"))
	})

	t.Run("403: an admin token for another prefix", func(t *testing.T) {
		gw.put(t, "delete-outside/x", "the body")

		got := gw.send(t, request{
			method: http.MethodDelete, path: "/v1/objects/delete-outside/x", authorization: "Bearer " + token(t, AccessAdmin, "delete-elsewhere"),
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
		wantEqual(t, "read back", gw.get(t, "delete-outside/x"), objectAnswer("the body"))
	})
}

// Other methods on /v1/objects/<key>
func TestObjectOtherMethods(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("405: POST", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodPost, path: "/v1/objects/post/x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, errorAnswer(http.StatusMethodNotAllowed, CodeBadRequest, "method not allowed").with("Allow", "GET, HEAD, PUT, DELETE"))
	})
}

// DELETE /v1/tree/<prefix>
func TestDeleteTree(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("200: an admin token for the prefix", func(t *testing.T) {
		gw.put(t, "tree-200/b1/kbo-backup.json", "index")
		gw.put(t, "tree-200/b1/etcd/artifact.json", "artifact")
		gw.put(t, "tree-200/b10/kbo-backup.json", "index")

		got := gw.send(t, request{
			method: http.MethodDelete, path: "/v1/tree/tree-200/b1", authorization: "Bearer " + token(t, AccessAdmin, "tree-200/b1"),
		})

		wantEqual(t, "answer", got, jsonAnswer(http.StatusOK, `{"deleted":2}`+"\n"))
		wantEqual(t, "listing", list(t, gw, "tree-200"), jsonAnswer(http.StatusOK,
			`{"objects":[],"prefixes":["tree-200/b10"]}`+"\n"))
	})

	t.Run("400: no prefix", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/tree/", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeInvalidKey, "invalid object key"))
	})

	t.Run("400: an invalid prefix", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/tree/tree-400//x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeInvalidKey, `invalid object key: "tree-400//x": empty path segment`))
	})

	t.Run("401: no token", func(t *testing.T) {
		gw.put(t, "tree-401/x", "the body")

		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/tree/tree-401"})

		wantEqual(t, "answer", got, noTokenAnswer)
		wantEqual(t, "read back", gw.get(t, "tree-401/x"), objectAnswer("the body"))
	})

	t.Run("403: a write token for the prefix", func(t *testing.T) {
		gw.put(t, "tree-write/x", "the body")

		got := gw.send(t, request{
			method: http.MethodDelete, path: "/v1/tree/tree-write", authorization: "Bearer " + token(t, AccessWrite, "tree-write"),
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
		wantEqual(t, "read back", gw.get(t, "tree-write/x"), objectAnswer("the body"))
	})

	t.Run("403: an admin token for a prefix below", func(t *testing.T) {
		gw.put(t, "tree-above/b1/x", "the body")

		got := gw.send(t, request{
			method: http.MethodDelete, path: "/v1/tree/tree-above", authorization: "Bearer " + token(t, AccessAdmin, "tree-above/b1"),
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
		wantEqual(t, "read back", gw.get(t, "tree-above/b1/x"), objectAnswer("the body"))
	})

	t.Run("405: GET", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/tree/tree-405", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, errorAnswer(http.StatusMethodNotAllowed, CodeBadRequest, "method not allowed").with("Allow", "DELETE"))
	})
}

// list lists a prefix through the gateway, with an admin token.
func list(t *testing.T, gw *testGateway, prefix string) answer {
	t.Helper()
	return gw.send(t, request{method: http.MethodGet, path: "/v1/list/" + prefix, authorization: "Bearer " + adminToken})
}

// GET /v1/list/<prefix>
func TestList(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("200: a read token for the prefix", func(t *testing.T) {
		gw.put(t, "list-200/kbo-backup.json", "index")
		gw.put(t, "list-200/etcd/artifact.json", "artifact")

		got := gw.send(t, request{
			method: http.MethodGet, path: "/v1/list/list-200", authorization: "Bearer " + token(t, AccessRead, "list-200"),
		})

		wantEqual(t, "answer", got, jsonAnswer(http.StatusOK,
			`{"objects":[{"key":"list-200/kbo-backup.json","size":5,"modified":"`+aTime+`"}],"prefixes":["list-200/etcd"]}`+"\n"))
	})

	t.Run("200: an empty prefix", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/list/list-empty", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, jsonAnswer(http.StatusOK, `{"objects":[],"prefixes":[]}`+"\n"))
	})

	t.Run("400: an invalid prefix", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/list/list-400//x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeInvalidKey, `invalid object key: "list-400//x": empty path segment`))
	})

	t.Run("401: no token", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/list/list-401"})

		wantEqual(t, "answer", got, noTokenAnswer)
	})

	t.Run("403: a write token for the prefix", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodGet, path: "/v1/list/list-write", authorization: "Bearer " + token(t, AccessWrite, "list-write"),
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
	})

	t.Run("403: a read token for a prefix below", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodGet, path: "/v1/list/list-above", authorization: "Bearer " + token(t, AccessRead, "list-above/b1"),
		})

		wantEqual(t, "answer", got, forbiddenAnswer)
	})

	t.Run("405: DELETE", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/list/list-405", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, errorAnswer(http.StatusMethodNotAllowed, CodeBadRequest, "method not allowed").with("Allow", "GET"))
	})
}

// An unknown path
func TestUnknownPath(t *testing.T) {
	gw := startGateway(t, nil)

	t.Run("404: with a token", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v2/objects/x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, errorAnswer(http.StatusNotFound, CodeNotFound, "no such endpoint"))
	})

	t.Run("401: without a token", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v2/objects/x"})

		wantEqual(t, "answer", got, noTokenAnswer)
	})
}

// The gateway checks a key as it was sent, decoded but never cleaned: no
// mux redirects a path with dot segments to another key first.
func TestDotSegmentsAreRefused(t *testing.T) {
	gw := startGateway(t, nil)
	gw.put(t, "secret", "the body")

	t.Run("400: GET of an object with dot segments", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/a/../secret", authorization: "Bearer " + token(t, AccessRead, "a")})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeInvalidKey, `invalid object key: "a/../secret": path segment ".."`))
	})

	t.Run("400: GET of an object with percent-encoded dot segments", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/a/%2e%2e/secret", authorization: "Bearer " + token(t, AccessRead, "a")})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeInvalidKey, `invalid object key: "a/../secret": path segment ".."`))
	})

	t.Run("400: GET of an object with a percent-encoded slash", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/a%2f..%2fsecret", authorization: "Bearer " + token(t, AccessRead, "a")})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeInvalidKey, `invalid object key: "a/../secret": path segment ".."`))
	})

	t.Run("400: DELETE of a tree with dot segments", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/tree/a/..", authorization: "Bearer " + token(t, AccessAdmin, "a")})

		wantEqual(t, "answer", got, errorAnswer(http.StatusBadRequest, CodeInvalidKey, `invalid object key: "a/..": path segment ".."`))
		wantEqual(t, "read back", gw.get(t, "secret"), objectAnswer("the body"))
	})
}

// A gateway with ReadOnly set, on a storage that holds one object.
func TestReadOnlyGateway(t *testing.T) {
	gw := startGateway(t, func(s *Server) {
		if _, err := s.Store.Put(t.Context(), "ro/x", strings.NewReader("the body")); err != nil {
			t.Fatal(err)
		}
		s.ReadOnly = true
	})

	t.Run("200: GET", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/ro/x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, objectAnswer("the body"))
	})

	t.Run("403: PUT", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/ro/y", authorization: "Bearer " + adminToken,
			body: strings.NewReader("the body"), sha256: theBodySHA256,
		})

		wantEqual(t, "answer", got, readOnlyAnswer)
		wantEqual(t, "read back", gw.get(t, "ro/y"), notFound("ro/y"))
	})

	t.Run("403: DELETE of an object", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/objects/ro/x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, readOnlyAnswer)
		wantEqual(t, "read back", gw.get(t, "ro/x"), objectAnswer("the body"))
	})

	t.Run("403: DELETE of a tree", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/tree/ro", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, readOnlyAnswer)
		wantEqual(t, "read back", gw.get(t, "ro/x"), objectAnswer("the body"))
	})
}

// A gateway with a ReaderKey.
func TestGatewayWithAReaderKey(t *testing.T) {
	gw := startGateway(t, func(s *Server) { s.ReaderKey = testReaderKey })

	t.Run("200: GET with a read token of the reader key", func(t *testing.T) {
		gw.put(t, "backups/b1/x", "the body")

		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/backups/b1/x", authorization: "Bearer " + readerRead})

		wantEqual(t, "answer", got, objectAnswer("the body"))
	})

	t.Run("401: PUT with a write token of the reader key", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/backups/b1/y", authorization: "Bearer " + readerWrite,
			body: strings.NewReader("the body"), sha256: theBodySHA256,
		})

		wantEqual(t, "answer", got, errorAnswer(http.StatusUnauthorized, CodeUnauthorized, "invalid token: a reader key only signs read tokens"))
		wantEqual(t, "read back", gw.get(t, "backups/b1/y"), notFound("backups/b1/y"))
	})
}

// A gateway with one upload slot.
func TestUploadLimit(t *testing.T) {
	gw := startGateway(t, func(s *Server) { s.MaxUploads = 1; s.QueueTimeout = 20 * time.Millisecond })

	t.Run("503: an upload while the only slot is taken", func(t *testing.T) {
		first := newHeldReader("first")
		firstDone := make(chan answer, 1)
		go func() {
			a, err := gw.do(request{
				method: http.MethodPut, path: "/v1/objects/limit/first", authorization: "Bearer " + adminToken,
				body: first, sha256: sha256Hex("first"),
			})
			if err != nil {
				a.ReadErr = err.Error()
			}
			firstDone <- a
		}()
		first.waitUntilRead(t)

		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/limit/second", authorization: "Bearer " + adminToken,
			body: strings.NewReader("second"), sha256: sha256Hex("second"),
		})

		wantEqual(t, "answer", got, errorAnswer(http.StatusServiceUnavailable, CodeBusy, "too many uploads are in progress").with("Retry-After", "30"))
		first.release()
		wantEqual(t, "the first upload's status", (<-firstDone).Status, http.StatusOK)
		wantEqual(t, "an upload after the slot was freed", gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/limit/second", authorization: "Bearer " + adminToken,
			body: strings.NewReader("second"), sha256: sha256Hex("second"),
		}).Status, http.StatusOK)
	})
}

// heldReader delivers its data and then holds the stream until released.
type heldReader struct {
	data     []byte
	read     chan struct{}
	released chan struct{}
	once     sync.Once
}

func newHeldReader(data string) *heldReader {
	return &heldReader{data: []byte(data), read: make(chan struct{}), released: make(chan struct{})}
}

func (r *heldReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	r.once.Do(func() { close(r.read) })
	<-r.released
	return 0, io.EOF
}

// waitUntilRead waits until the data was read: the gateway asked for the
// body, so its upload holds a slot.
func (r *heldReader) waitUntilRead(t *testing.T) {
	t.Helper()
	select {
	case <-r.read:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload never started")
	}
}

func (r *heldReader) release() { close(r.released) }

// A gateway whose storage is down.
func TestStorageDown(t *testing.T) {
	gw := startGateway(t, nil)
	gw.storage.fail(&wrapped{msg: "dial tcp: connection refused", err: store.ErrUnavailable})
	down := errorAnswer(http.StatusServiceUnavailable, CodeUnavailable, "dial tcp: connection refused")

	t.Run("503: PUT", func(t *testing.T) {
		got := gw.send(t, request{
			method: http.MethodPut, path: "/v1/objects/down/x", authorization: "Bearer " + adminToken,
			body: strings.NewReader("the body"), sha256: theBodySHA256,
		})

		wantEqual(t, "answer", got, down)
	})

	t.Run("503: GET", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/down/x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, down)
	})

	t.Run("503: HEAD", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodHead, path: "/v1/objects/down/x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, answer{Status: http.StatusServiceUnavailable, Header: map[string]string{"Content-Type": "application/json"}})
	})

	t.Run("503: DELETE of an object", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/objects/down/x", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, down)
	})

	t.Run("503: DELETE of a tree", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodDelete, path: "/v1/tree/down", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, down)
	})

	t.Run("503: list", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/list/down", authorization: "Bearer " + adminToken})

		wantEqual(t, "answer", got, down)
	})
}

// wrapped is an error with a message of its own that is err.
type wrapped struct {
	msg string
	err error
}

func (w *wrapped) Error() string { return w.msg }
func (w *wrapped) Unwrap() error { return w.err }

// A gateway whose storage breaks off in the middle of every object.
func TestStorageBreaksOff(t *testing.T) {
	gw := startGateway(t, func(s *Server) { s.Store = halfStore{s.Store} })
	// Larger than the server's write buffer, so that the answer's head
	// and the first half are sent before the storage breaks off.
	body := strings.Repeat("0123456789abcdef", 4<<10)
	gw.put(t, "broken/x", body)

	t.Run("200: GET of an object, aborted after half of it", func(t *testing.T) {
		got := gw.send(t, request{method: http.MethodGet, path: "/v1/objects/broken/x", authorization: "Bearer " + adminToken})

		want := objectAnswer(body)
		want.Body = body[:len(body)/2]
		want.ReadErr = "unexpected EOF"
		wantEqual(t, "answer", got, want)
	})
}

// halfStore delivers only the first half of every object, then fails.
type halfStore struct{ store.Store }

func (s halfStore) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	r, obj, err := s.Store.Get(ctx, key)
	if err != nil {
		return nil, obj, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(r, obj.Size/2), brokenReader{errors.New("stale file handle")}), r}, obj, nil
}

// brokenReader fails every Read.
type brokenReader struct{ err error }

func (r brokenReader) Read([]byte) (int, error) { return 0, r.err }
