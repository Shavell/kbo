package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestRequireToken checks which Authorization headers reach the MCP
// server's handler.
func TestRequireToken(t *testing.T) {
	const token = "0123456789abcdef-mcp"
	// answer is what a client gets, compared whole.
	type answer struct {
		Status    int
		Challenge string
		Body      string
	}
	passed := answer{Status: http.StatusOK, Body: "reached"}
	refused := answer{Status: http.StatusUnauthorized, Challenge: "Bearer", Body: "a valid bearer token is required\n"}
	for _, tc := range []struct {
		name   string
		header string
		want   answer
	}{
		{"the token", "Bearer " + token, passed},
		{"the scheme in lower case", "bearer " + token, passed},
		{"the scheme in capitals", "BEARER " + token, passed},
		{"no header", "", refused},
		{"another token", "Bearer 0123456789abcdef-xyz", refused},
		{"the token and more", "Bearer " + token + "x", refused},
		{"the token without its last character", "Bearer " + token[:len(token)-1], refused},
		{"two spaces before the token", "Bearer  " + token, refused},
		{"the scheme without a token", "Bearer", refused},
		{"the token without a scheme", token, refused},
		{"another scheme", "Basic " + token, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := requireToken(token, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("reached"))
			}))
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			got := answer{Status: rec.Code, Challenge: rec.Header().Get("WWW-Authenticate"), Body: rec.Body.String()}
			if got != tc.want {
				t.Errorf("answer = %+v, want %+v", got, tc.want)
			}
		})
	}
}
