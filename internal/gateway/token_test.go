package gateway

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestSignAndVerifyRoundTrip(t *testing.T) {
	key := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	want := Claims{Access: AccessWrite, Prefix: "backups/nightly/volumes/shop/data", Expires: now.Add(time.Hour).Unix(), Subject: "backup/nightly"}

	token, err := Sign(key, want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Verify(key, token, now)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("claims = %+v, want %+v", got, want)
	}
}

func TestVerifyRefusesAnExpiredToken(t *testing.T) {
	key := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	token, err := Sign(key, Claims{Access: AccessRead, Expires: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(key, token, now); !errors.Is(err, ErrToken) {
		t.Fatalf("Verify at the expiry second = %v, want ErrToken", err)
	}
	if _, err := Verify(key, token, now.Add(-time.Second)); err != nil {
		t.Fatalf("Verify one second before expiry = %v, want nil", err)
	}
}

func TestVerifyRefusesAnotherKey(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	token, err := Sign(testKey(t), Claims{Access: AccessAdmin, Expires: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(testKey(t), token, now); !errors.Is(err, ErrToken) {
		t.Fatalf("Verify with another key = %v, want ErrToken", err)
	}
}

func TestVerifyRefusesTamperedClaims(t *testing.T) {
	key := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	token, err := Sign(key, Claims{Access: AccessRead, Prefix: "backups/a", Expires: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	_, sig, _ := strings.Cut(token, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"a":"a","e":9999999999}`)) + "." + sig
	if _, err := Verify(key, forged, now); !errors.Is(err, ErrToken) {
		t.Fatalf("Verify of forged claims = %v, want ErrToken", err)
	}
}

func TestVerifyRefusesMalformedTokens(t *testing.T) {
	key := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	for _, token := range []string{"", ".", "abc", "abc.def", "a.b.c", "!!!.???", "e30."} {
		if _, err := Verify(key, token, now); !errors.Is(err, ErrToken) {
			t.Errorf("Verify(%q) = %v, want ErrToken", token, err)
		}
	}
}

func TestVerifyRefusesAShortKey(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	token, err := Sign(testKey(t), Claims{Access: AccessRead, Expires: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(nil, token, now); !errors.Is(err, ErrToken) {
		t.Fatalf("Verify with an empty key = %v, want ErrToken", err)
	}
}

func TestSignRefusesBadInput(t *testing.T) {
	key := testKey(t)
	cases := map[string]struct {
		key    []byte
		claims Claims
	}{
		"short key":      {key[:8], Claims{Access: AccessRead, Expires: 1}},
		"unknown access": {key, Claims{Access: "x", Expires: 1}},
		"empty access":   {key, Claims{Expires: 1}},
		"prefix escapes": {key, Claims{Access: AccessRead, Prefix: "backups/../other", Expires: 1}},
		"prefix slash":   {key, Claims{Access: AccessRead, Prefix: "/backups", Expires: 1}},
	}
	for name, tc := range cases {
		if _, err := Sign(tc.key, tc.claims); err == nil {
			t.Errorf("%s: Sign succeeded, want an error", name)
		}
	}
}

func TestClaimsScope(t *testing.T) {
	const prefix = "backups/nightly/volumes/shop/data"
	cases := []struct {
		name                string
		claims              Claims
		key                 string
		read, write, delete bool
	}{
		{"read token reads below its prefix", Claims{Access: AccessRead, Prefix: prefix}, prefix + "/artifact.json", true, false, false},
		{"read token reads its prefix itself", Claims{Access: AccessRead, Prefix: prefix}, prefix, true, false, false},
		{"read token is refused outside its prefix", Claims{Access: AccessRead, Prefix: prefix}, "backups/nightly/etcd/artifact.json", false, false, false},
		{"a sibling with the same leading characters is outside", Claims{Access: AccessRead, Prefix: prefix}, prefix + "-2/artifact.json", false, false, false},
		{"write token writes below its prefix", Claims{Access: AccessWrite, Prefix: prefix}, prefix + "/data.tar.zst.00000", false, true, false},
		{"write token cannot read back", Claims{Access: AccessWrite, Prefix: prefix}, prefix + "/artifact.json", false, true, false},
		{"write token is refused outside its prefix", Claims{Access: AccessWrite, Prefix: prefix}, "backups/other/kbo-backup.json", false, false, false},
		{"admin token does everything below its prefix", Claims{Access: AccessAdmin, Prefix: "backups/nightly"}, "backups/nightly/kbo-backup.json", true, true, true},
		{"admin token is refused outside its prefix", Claims{Access: AccessAdmin, Prefix: "backups/nightly"}, "backups/weekly/kbo-backup.json", false, false, false},
		{"admin token without a prefix covers every key", Claims{Access: AccessAdmin}, "restores/r1/report.json", true, true, true},
	}
	for _, tc := range cases {
		if got := tc.claims.AllowsRead(tc.key); got != tc.read {
			t.Errorf("%s: AllowsRead = %v, want %v", tc.name, got, tc.read)
		}
		if got := tc.claims.AllowsWrite(tc.key); got != tc.write {
			t.Errorf("%s: AllowsWrite = %v, want %v", tc.name, got, tc.write)
		}
		if got := tc.claims.AllowsDelete(tc.key); got != tc.delete {
			t.Errorf("%s: AllowsDelete = %v, want %v", tc.name, got, tc.delete)
		}
	}
}

// FuzzVerify checks that no input makes Verify panic or accept a token that
// was not signed with the key.
func FuzzVerify(f *testing.F) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Unix(1_800_000_000, 0)
	valid, err := Sign(key, Claims{Access: AccessRead, Prefix: "backups/a", Expires: now.Add(time.Hour).Unix()})
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range []string{valid, "", ".", "a.b", "e30.e30", valid + "x", "x" + valid} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, token string) {
		claims, err := Verify(key, token, now)
		if err != nil {
			return
		}
		if _, err := Sign(key, claims); err != nil {
			t.Fatalf("Verify accepted claims that Sign refuses: %+v: %v", claims, err)
		}
	})
}

func TestVerifyWithReaderAcceptsOnlyReadTokensOfTheReaderKey(t *testing.T) {
	key, readerKey := testKey(t), testKey(t)
	now := time.Unix(1_800_000_000, 0)
	sign := func(k []byte, access Access, expires time.Time) string {
		t.Helper()
		token, err := Sign(k, Claims{Access: access, Prefix: "backups/b1", Expires: expires.Unix(), Subject: "reader"})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	later := now.Add(time.Hour)
	for _, tc := range []struct {
		name  string
		token string
		ok    bool
	}{
		{"admin token of the key", sign(key, AccessAdmin, later), true},
		{"read token of the reader key", sign(readerKey, AccessRead, later), true},
		{"write token of the reader key", sign(readerKey, AccessWrite, later), false},
		{"admin token of the reader key", sign(readerKey, AccessAdmin, later), false},
		{"expired read token of the reader key", sign(readerKey, AccessRead, now), false},
		{"read token of a third key", sign(testKey(t), AccessRead, later), false},
	} {
		c, err := VerifyWithReader(key, readerKey, tc.token, now)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if !tc.ok && (err == nil || !errors.Is(err, ErrToken)) {
			t.Errorf("%s: accepted (%+v, %v)", tc.name, c, err)
		}
	}
	if _, err := VerifyWithReader(key, nil, sign(readerKey, AccessRead, later), now); !errors.Is(err, ErrToken) {
		t.Errorf("a reader token is accepted without a reader key: %v", err)
	}
}

// FuzzVerifyWithReader checks that no input makes VerifyWithReader panic
// and that a token accepted through the reader key only reads.
func FuzzVerifyWithReader(f *testing.F) {
	key := []byte("0123456789abcdef0123456789abcdef")
	readerKey := []byte("fedcba9876543210fedcba9876543210")
	now := time.Unix(1_800_000_000, 0)
	for _, access := range []Access{AccessRead, AccessWrite, AccessAdmin} {
		token, err := Sign(readerKey, Claims{Access: access, Prefix: "backups/a", Expires: now.Add(time.Hour).Unix()})
		if err != nil {
			f.Fatal(err)
		}
		f.Add(token)
	}
	f.Add("")
	f.Fuzz(func(t *testing.T, token string) {
		claims, err := VerifyWithReader(key, readerKey, token, now)
		if err != nil {
			return
		}
		if _, err := Verify(key, token, now); err != nil && claims.Access != AccessRead {
			t.Fatalf("the reader key granted %q", claims.Access)
		}
	})
}
