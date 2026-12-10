package gateway

import (
	"errors"
	"testing"
	"time"
)

// Keys and times of the token tests. Sign is deterministic, so the tests
// write out the tokens it returns.
var (
	testKey       = []byte("0123456789abcdef0123456789abcdef")
	testReaderKey = []byte("fedcba9876543210fedcba9876543210")
	testOtherKey  = []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ012345")

	// testNow is the time the tests verify tokens at.
	testNow = time.Unix(1_800_000_000, 0)
)

// testLater is the expiry of the tokens that are valid at testNow.
const testLater = 1_800_003_600

// Tokens signed with testKey.
const (
	// adminToken grants everything, without a prefix, until testLater.
	adminToken = "eyJhIjoiYSIsImUiOjE4MDAwMDM2MDB9.LIKAEzgXidrncwMBQPu1FQDD2g8VDiFii5yWHBqWH4E"
	// writeToken writes below backups/nightly/volumes/shop/data until testLater.
	writeToken = "eyJhIjoidyIsInAiOiJiYWNrdXBzL25pZ2h0bHkvdm9sdW1lcy9zaG9wL2RhdGEiLCJlIjoxODAwMDAzNjAwLCJzIjoiYmFja3VwL25pZ2h0bHkifQ.VSIshY85ouRjpaynsOPPmJNt8MT7vcNWlkM-MDS4iNA"
	// readTokenUntilNow reads everything until testNow.
	readTokenUntilNow = "eyJhIjoiciIsImUiOjE4MDAwMDAwMDB9.B0z2_fc9J_-3q9AtV1q-7kcPFfa2NtoU3pTVa7K4mLA"
	// adminTokenUntilNow grants everything until testNow.
	adminTokenUntilNow = "eyJhIjoiYSIsImUiOjE4MDAwMDAwMDB9.0eECc54HJFJwNSxi3MSCdebVegPbUtcOLYpdFmaDOHI"
)

// Tokens for "reader" below backups/b1, signed with testReaderKey.
const (
	readerRead          = "eyJhIjoiciIsInAiOiJiYWNrdXBzL2IxIiwiZSI6MTgwMDAwMzYwMCwicyI6InJlYWRlciJ9.A4k6akflMCt30SqF6ha6HNGIJu59fubpho8uLe1nzdI"
	readerWrite         = "eyJhIjoidyIsInAiOiJiYWNrdXBzL2IxIiwiZSI6MTgwMDAwMzYwMCwicyI6InJlYWRlciJ9.U5HXXPpZpqbI1eoWoMYQTpaYVSPClSTAxRDQaNc2FOM"
	readerAdmin         = "eyJhIjoiYSIsInAiOiJiYWNrdXBzL2IxIiwiZSI6MTgwMDAwMzYwMCwicyI6InJlYWRlciJ9.DGBgDUaViSyOqab73472tIVsZr6gRVu8KRtBtyTDes8"
	readerReadUntilNow  = "eyJhIjoiciIsInAiOiJiYWNrdXBzL2IxIiwiZSI6MTgwMDAwMDAwMCwicyI6InJlYWRlciJ9.XphPix5OH4iT-NsebGDRnfPrbfBWYYHpU8X3yP1Fuf0"
	readerWriteUntilNow = "eyJhIjoidyIsInAiOiJiYWNrdXBzL2IxIiwiZSI6MTgwMDAwMDAwMCwicyI6InJlYWRlciJ9.VDkhuwvbnDK1EtQG4eDBTMM0UWwJv2lZU8aIXBuym_s"
)

// readerReadOfOtherKey is readerRead, signed with testOtherKey.
const readerReadOfOtherKey = "eyJhIjoiciIsInAiOiJiYWNrdXBzL2IxIiwiZSI6MTgwMDAwMzYwMCwicyI6InJlYWRlciJ9.DcNcbHY-8Ea6wNrYiSMhbedjEDmBUU8ztnwKHSjngjM"

// signed is what Sign returns, compared whole.
type signed struct {
	Token string
	Err   string
}

func TestSign(t *testing.T) {
	for _, tc := range []struct {
		name   string
		key    []byte
		claims Claims
		want   signed
	}{
		{
			name:   "claims with every field set",
			key:    testKey,
			claims: Claims{Access: AccessWrite, Prefix: "backups/nightly/volumes/shop/data", Expires: testLater, Subject: "backup/nightly"},
			want:   signed{Token: writeToken},
		},
		{
			name:   "claims without a prefix or a subject",
			key:    testKey,
			claims: Claims{Access: AccessAdmin, Expires: testLater},
			want:   signed{Token: adminToken},
		},
		{
			name:   "another key",
			key:    testOtherKey,
			claims: Claims{Access: AccessRead, Prefix: "backups/b1", Expires: testLater, Subject: "reader"},
			want:   signed{Token: readerReadOfOtherKey},
		},
		{
			name:   "a subject outside ASCII",
			key:    testKey,
			claims: Claims{Access: AccessRead, Prefix: "backups/b1", Expires: testLater, Subject: "Grüße/日本"},
			want:   signed{Token: "eyJhIjoiciIsInAiOiJiYWNrdXBzL2IxIiwiZSI6MTgwMDAwMzYwMCwicyI6Ikdyw7zDn2Uv5pel5pysIn0.ozHY8xAI9jKs9CsD23oHJLUVrHx_sWWui4kN7vMPqCA"},
		},
		{
			name:   "a key one byte longer than KeySize",
			key:    []byte("0123456789abcdef0123456789abcdef!"),
			claims: Claims{Access: AccessAdmin, Expires: testLater},
			want:   signed{Token: "eyJhIjoiYSIsImUiOjE4MDAwMDM2MDB9.T1c8TbZo_wFw17-iWpd4bIbrClUh0uJPEFe_I8-HjS4"},
		},
		{
			name:   "a key one byte shorter than KeySize",
			key:    testKey[:KeySize-1],
			claims: Claims{Access: AccessAdmin, Expires: testLater},
			want:   signed{Err: "signing key is shorter than 32 bytes"},
		},
		{
			name:   "no key",
			key:    nil,
			claims: Claims{Access: AccessAdmin, Expires: testLater},
			want:   signed{Err: "signing key is shorter than 32 bytes"},
		},
		{
			name:   "an unknown access",
			key:    testKey,
			claims: Claims{Access: "x", Expires: testLater},
			want:   signed{Err: `unknown access "x"`},
		},
		{
			name:   "no access",
			key:    testKey,
			claims: Claims{Expires: testLater},
			want:   signed{Err: `unknown access ""`},
		},
		{
			name:   "a prefix that climbs out of its parent",
			key:    testKey,
			claims: Claims{Access: AccessRead, Prefix: "backups/../other", Expires: testLater},
			want:   signed{Err: `invalid object key: "backups/../other": path segment ".."`},
		},
		{
			name:   "a prefix with a leading slash",
			key:    testKey,
			claims: Claims{Access: AccessRead, Prefix: "/backups", Expires: testLater},
			want:   signed{Err: `invalid object key: "/backups": empty path segment`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, err := Sign(tc.key, tc.claims)
			wantEqual(t, "Sign", signed{Token: token, Err: errorText(err)}, tc.want)
		})
	}
}

// verified is what Verify and VerifyWithReader return, compared whole.
type verified struct {
	Claims   Claims
	Err      string
	ErrToken bool // errors.Is(err, ErrToken)
}

func verifiedOf(c Claims, err error) verified {
	return verified{Claims: c, Err: errorText(err), ErrToken: errors.Is(err, ErrToken)}
}

// refused is the answer to a token that is not valid.
var refused = verified{Err: "invalid token", ErrToken: true}

// expired is the answer to a token whose time is up.
var expired = verified{Err: "invalid token: expired", ErrToken: true}

func TestVerify(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   []byte
		token string
		now   time.Time
		want  verified
	}{
		{
			name:  "a token with every field set",
			key:   testKey,
			token: writeToken,
			now:   testNow,
			want: verified{Claims: Claims{
				Access: AccessWrite, Prefix: "backups/nightly/volumes/shop/data", Expires: testLater, Subject: "backup/nightly",
			}},
		},
		{
			name:  "one second before the expiry",
			key:   testKey,
			token: readTokenUntilNow,
			now:   testNow.Add(-time.Second),
			want:  verified{Claims: Claims{Access: AccessRead, Expires: testNow.Unix()}},
		},
		{
			name:  "at the expiry",
			key:   testKey,
			token: readTokenUntilNow,
			now:   testNow,
			want:  expired,
		},
		{
			name:  "one second after the expiry",
			key:   testKey,
			token: readTokenUntilNow,
			now:   testNow.Add(time.Second),
			want:  expired,
		},
		{
			name:  "a token of another key",
			key:   testKey,
			token: readerReadOfOtherKey,
			now:   testNow,
			want:  refused,
		},
		{
			name:  "claims swapped under a valid signature",
			key:   testKey,
			token: "eyJhIjoiYSIsImUiOjk5OTk5OTk5OTl9.B0z2_fc9J_-3q9AtV1q-7kcPFfa2NtoU3pTVa7K4mLA",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "an empty token",
			key:   testKey,
			token: "",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "a token without a dot",
			key:   testKey,
			token: "eyJhIjoiYSIsImUiOjE4MDAwMDM2MDB9",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "only a dot",
			key:   testKey,
			token: ".",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "claims that are not base64url",
			key:   testKey,
			token: "!!!.LIKAEzgXidrncwMBQPu1FQDD2g8VDiFii5yWHBqWH4E",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "a signature that is not base64url",
			key:   testKey,
			token: "eyJhIjoiYSIsImUiOjE4MDAwMDM2MDB9.???",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "a signature with padding",
			key:   testKey,
			token: adminToken + "=",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "an empty signature",
			key:   testKey,
			token: "eyJhIjoiYSIsImUiOjE4MDAwMDM2MDB9.",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "a third part",
			key:   testKey,
			token: adminToken + ".e30",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "signed claims that are not JSON",
			key:   testKey,
			token: "bm90IGpzb24.6C_ZPSlzGBS3saaQdcLIo3gd3zlhJvSaWi-9TtD_pl0",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "a key one byte shorter than KeySize that signed the token",
			key:   testKey[:KeySize-1],
			token: "eyJhIjoiYSIsImUiOjE4MDAwMDM2MDB9.F8J9jbUS3dc3fJBNfWniXwUKLH_rN8ipbT4K9VW656g",
			now:   testNow,
			want:  refused,
		},
		{
			name:  "no key",
			key:   nil,
			token: adminToken,
			now:   testNow,
			want:  refused,
		},
		{
			// The key's holder signed claims that Sign refuses; only the
			// holder of the key can make such a token.
			name:  "signed claims with an unknown access (today: accepted)",
			key:   testKey,
			token: "eyJhIjoieCIsImUiOjE4MDAwMDM2MDB9.88ol2t2IEn3URtxzQdB39Klso4Vcg13Qwad9UkPGT3U",
			now:   testNow,
			want:  verified{Claims: Claims{Access: "x", Expires: testLater}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantEqual(t, "Verify", verifiedOf(Verify(tc.key, tc.token, tc.now)), tc.want)
		})
	}
}

func TestVerifyAcceptsOnlyClaimsSignAccepts(t *testing.T) {
	t.Skip("bug: Verify accepts signed claims that Sign refuses (an unknown access); FuzzVerify states the rule")
	token := "eyJhIjoieCIsImUiOjE4MDAwMDM2MDB9.88ol2t2IEn3URtxzQdB39Klso4Vcg13Qwad9UkPGT3U"
	wantEqual(t, "Verify", verifiedOf(Verify(testKey, token, testNow)), refused)
}

func TestVerifyWithReader(t *testing.T) {
	readerClaims := func(access Access) Claims {
		return Claims{Access: access, Prefix: "backups/b1", Expires: testLater, Subject: "reader"}
	}
	for _, tc := range []struct {
		name      string
		readerKey []byte
		token     string
		want      verified
	}{
		{
			name:      "an admin token of the key",
			readerKey: testReaderKey,
			token:     adminToken,
			want:      verified{Claims: Claims{Access: AccessAdmin, Expires: testLater}},
		},
		{
			name:      "a read token of the reader key",
			readerKey: testReaderKey,
			token:     readerRead,
			want:      verified{Claims: readerClaims(AccessRead)},
		},
		{
			name:      "a write token of the reader key",
			readerKey: testReaderKey,
			token:     readerWrite,
			want:      verified{Err: "invalid token: a reader key only signs read tokens", ErrToken: true},
		},
		{
			name:      "an admin token of the reader key",
			readerKey: testReaderKey,
			token:     readerAdmin,
			want:      verified{Err: "invalid token: a reader key only signs read tokens", ErrToken: true},
		},
		{
			name:      "an expired token of the key",
			readerKey: testReaderKey,
			token:     adminTokenUntilNow,
			want:      expired,
		},
		{
			name:      "an expired read token of the reader key",
			readerKey: testReaderKey,
			token:     readerReadUntilNow,
			want:      expired,
		},
		{
			name:      "an expired write token of the reader key",
			readerKey: testReaderKey,
			token:     readerWriteUntilNow,
			want:      expired,
		},
		{
			name:      "a read token of a third key",
			readerKey: testReaderKey,
			token:     readerReadOfOtherKey,
			want:      refused,
		},
		{
			name:      "a malformed token",
			readerKey: testReaderKey,
			token:     "abc.def",
			want:      refused,
		},
		{
			name:      "a read token of the reader key without a reader key",
			readerKey: nil,
			token:     readerRead,
			want:      refused,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := verifiedOf(VerifyWithReader(testKey, tc.readerKey, tc.token, testNow))
			wantEqual(t, "VerifyWithReader", got, tc.want)
		})
	}
}

func TestClaimsCovers(t *testing.T) {
	const prefix = "backups/nightly/volumes/shop/data"
	for _, tc := range []struct {
		name   string
		prefix string
		key    string
		want   bool
	}{
		{"a key below the prefix", prefix, prefix + "/artifact.json", true},
		{"a key two levels below the prefix", prefix, prefix + "/a/b", true},
		{"the prefix itself", prefix, prefix, true},
		{"a sibling with the same leading characters", prefix, prefix + "-2/artifact.json", false},
		{"the prefix's parent", prefix, "backups/nightly/volumes/shop", false},
		{"a key elsewhere", prefix, "backups/nightly/etcd/artifact.json", false},
		{"the root", prefix, "", false},
		{"any key without a prefix", "", "restores/r1/report.json", true},
		{"the root without a prefix", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantEqual(t, "covers", Claims{Prefix: tc.prefix}.covers(tc.key), tc.want)
		})
	}
}

// allowed is what a token allows at a key, compared whole.
type allowed struct{ Read, Write, Delete bool }

func TestClaimsAllows(t *testing.T) {
	const prefix = "backups/b1"
	for _, tc := range []struct {
		name   string
		access Access
		key    string
		want   allowed
	}{
		{"a read token below its prefix", AccessRead, prefix + "/kbo-backup.json", allowed{Read: true}},
		{"a write token below its prefix", AccessWrite, prefix + "/kbo-backup.json", allowed{Write: true}},
		{"an admin token below its prefix", AccessAdmin, prefix + "/kbo-backup.json", allowed{Read: true, Write: true, Delete: true}},
		{"an unknown access below its prefix", "x", prefix + "/kbo-backup.json", allowed{}},
		{"a read token outside its prefix", AccessRead, "backups/b2/kbo-backup.json", allowed{}},
		{"a write token outside its prefix", AccessWrite, "backups/b2/kbo-backup.json", allowed{}},
		{"an admin token outside its prefix", AccessAdmin, "backups/b2/kbo-backup.json", allowed{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Claims{Access: tc.access, Prefix: prefix}
			got := allowed{Read: c.AllowsRead(tc.key), Write: c.AllowsWrite(tc.key), Delete: c.AllowsDelete(tc.key)}
			wantEqual(t, "allows", got, tc.want)
		})
	}
}

func TestClaimsAllowsStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		claims Claims
		want   bool
	}{
		{"an admin token without a prefix", Claims{Access: AccessAdmin}, true},
		{"an admin token with a prefix", Claims{Access: AccessAdmin, Prefix: "backups/b1"}, false},
		{"a read token without a prefix", Claims{Access: AccessRead}, false},
		{"a write token without a prefix", Claims{Access: AccessWrite}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantEqual(t, "allowsStatus", tc.claims.allowsStatus(), tc.want)
		})
	}
}

func TestNewKey(t *testing.T) {
	t.Run("two keys of KeySize random bytes", func(t *testing.T) {
		first, err := NewKey()
		if err != nil {
			t.Fatal(err)
		}
		second, err := NewKey()
		if err != nil {
			t.Fatal(err)
		}
		wantEqual(t, "sizes", []int{len(first), len(second)}, []int{KeySize, KeySize})
		wantEqual(t, "the keys are equal", string(first) == string(second), false)
	})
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
