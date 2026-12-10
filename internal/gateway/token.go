package gateway

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Shavell/kbo/internal/store"
)

// KeySize is the size in bytes of a gateway's signing key.
const KeySize = 32

// ErrToken is returned for a token that is malformed, forged or expired.
var ErrToken = errors.New("invalid token")

// errExpired is returned for a token with a valid signature whose time is up.
var errExpired = fmt.Errorf("%w: expired", ErrToken)

// errReaderAccess is returned for a token signed with a reader key that
// asks for more than reading.
var errReaderAccess = fmt.Errorf("%w: a reader key only signs read tokens", ErrToken)

// Access is what a token allows.
type Access string

const (
	// AccessRead allows Get, Stat and List.
	AccessRead Access = "r"
	// AccessWrite allows Put. It does not allow reading back.
	AccessWrite Access = "w"
	// AccessAdmin allows everything, including Delete and DeletePrefix.
	AccessAdmin Access = "a"
)

// Claims is the content of a gateway token. A token is valid for the keys
// below Prefix (every key when Prefix is empty) until Expires.
type Claims struct {
	// Access the token grants.
	Access Access `json:"a"`
	// Prefix limits the token to the keys below it. A token with a prefix
	// cannot list or touch anything outside.
	Prefix string `json:"p,omitempty"`
	// Expires is the Unix time in seconds after which the token is refused.
	Expires int64 `json:"e"`
	// Subject says who the token was issued to, for the gateway's log.
	Subject string `json:"s,omitempty"`
}

// NewKey returns a random signing key.
func NewKey() ([]byte, error) {
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return key, nil
}

// Sign returns the token for the claims: the base64url of the claims' JSON,
// a dot, and the base64url of its HMAC-SHA256 under key.
func Sign(key []byte, c Claims) (string, error) {
	if len(key) < KeySize {
		return "", fmt.Errorf("signing key is shorter than %d bytes", KeySize)
	}
	if err := c.check(); err != nil {
		return "", err
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString(payload) + "." + enc.EncodeToString(mac(key, payload)), nil
}

// Verify checks the token's signature and expiry and returns its claims.
func Verify(key []byte, token string, now time.Time) (Claims, error) {
	enc := base64.RawURLEncoding
	p, s, ok := strings.Cut(token, ".")
	if !ok {
		return Claims{}, ErrToken
	}
	payload, err := enc.DecodeString(p)
	if err != nil {
		return Claims{}, ErrToken
	}
	sig, err := enc.DecodeString(s)
	if err != nil {
		return Claims{}, ErrToken
	}
	if len(key) < KeySize || !hmac.Equal(sig, mac(key, payload)) {
		return Claims{}, ErrToken
	}
	var c Claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return Claims{}, ErrToken
	}
	// Only claims Sign issues count, even with a good signature.
	if c.check() != nil {
		return Claims{}, ErrToken
	}
	if now.Unix() >= c.Expires {
		return Claims{}, errExpired
	}
	return c, nil
}

// VerifyWithReader checks a token that was signed either with key, which
// signs every access, or with readerKey, which only signs read tokens
// (AccessRead). An empty readerKey disables the second key.
func VerifyWithReader(key, readerKey []byte, token string, now time.Time) (Claims, error) {
	c, err := Verify(key, token, now)
	if err == nil || len(readerKey) == 0 || errors.Is(err, errExpired) {
		return c, err
	}
	c, rerr := Verify(readerKey, token, now)
	switch {
	case rerr == nil && c.Access != AccessRead:
		return Claims{}, errReaderAccess
	case rerr == nil || errors.Is(rerr, errExpired):
		return c, rerr
	}
	return Claims{}, err
}

// AllowsRead reports whether the claims allow reading key, or listing the
// prefix key.
func (c Claims) AllowsRead(key string) bool {
	return (c.Access == AccessRead || c.Access == AccessAdmin) && c.covers(key)
}

// AllowsWrite reports whether the claims allow storing an object at key.
func (c Claims) AllowsWrite(key string) bool {
	return (c.Access == AccessWrite || c.Access == AccessAdmin) && c.covers(key)
}

// AllowsDelete reports whether the claims allow deleting key or the prefix key.
func (c Claims) AllowsDelete(key string) bool {
	return c.Access == AccessAdmin && c.covers(key)
}

// check reports whether the claims are ones Sign issues: a valid prefix
// and a known access.
func (c Claims) check() error {
	if err := store.ValidatePrefix(c.Prefix); err != nil {
		return err
	}
	switch c.Access {
	case AccessRead, AccessWrite, AccessAdmin:
		return nil
	}
	return fmt.Errorf("unknown access %q", c.Access)
}

// allowsStatus reports whether the claims allow reading the gateway's
// status: only an admin token without a prefix does.
func (c Claims) allowsStatus() bool {
	return c.Access == AccessAdmin && c.Prefix == ""
}

// covers reports whether key is the token's prefix or lies below it.
func (c Claims) covers(key string) bool {
	return c.Prefix == "" || key == c.Prefix || store.Below(key, c.Prefix)
}

func mac(key, payload []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(payload)
	return h.Sum(nil)
}
