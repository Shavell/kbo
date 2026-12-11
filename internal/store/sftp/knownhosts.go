package sftp

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // hashed known_hosts names are HMAC-SHA1 by definition
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Markers of known_hosts lines.
const (
	markerNone          = ""
	markerCertAuthority = "cert-authority"
	markerRevoked       = "revoked"
)

// maxKnownHosts limits the number of lines of a knownHosts setting.
const maxKnownHosts = 1000

// KnownHosts holds the host keys a server may present: the parsed
// knownHosts setting of an SFTP storage.
type KnownHosts struct {
	entries []knownHost
}

type knownHost struct {
	marker string
	// patterns are the host patterns of the line; nil for a bare key,
	// which stands for any host.
	patterns []string
	key      ssh.PublicKey
}

// HostKeyError says that a server presented a key that knownHosts does
// not hold, or one it revokes.
type HostKeyError struct {
	Address string
	Key     ssh.PublicKey
	Revoked bool
}

func (e *HostKeyError) Error() string {
	if e.Revoked {
		return fmt.Sprintf("the host key %s %s of %s is revoked in knownHosts", e.Key.Type(), ssh.FingerprintSHA256(e.Key), e.Address)
	}
	return fmt.Sprintf("the host key %s %s of %s is not in knownHosts", e.Key.Type(), ssh.FingerprintSHA256(e.Key), e.Address)
}

// ParseKnownHosts parses lines in the format of an OpenSSH known_hosts
// file and bare public keys ("ssh-ed25519 AAAA…"). Empty lines and lines
// starting with "#" are skipped. A text without any key is an error.
func ParseKnownHosts(text string) (*KnownHosts, error) {
	k := &KnownHosts{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		if len(k.entries) == maxKnownHosts {
			return nil, fmt.Errorf("knownHosts: more than %d keys", maxKnownHosts)
		}
		entry, err := parseKnownHost(line)
		if err != nil {
			return nil, fmt.Errorf("knownHosts line %d: %w", i+1, err)
		}
		k.entries = append(k.entries, entry)
	}
	if len(k.entries) == 0 {
		return nil, errors.New("knownHosts holds no key")
	}
	return k, nil
}

func parseKnownHost(line string) (knownHost, error) {
	fields := strings.Fields(line)
	marker := ""
	if strings.HasPrefix(fields[0], "@") {
		marker = fields[0]
		fields = fields[1:]
	}
	bare := len(fields) > 0 && isKeyAlgorithm(fields[0])
	if bare {
		// A bare key: the host field of a known_hosts line is added so
		// that one parser reads both forms.
		parts := []string{"*"}
		if marker != "" {
			parts = []string{marker, "*"}
		}
		line = strings.Join(append(parts, fields...), " ")
	}
	gotMarker, hosts, key, _, rest, err := ssh.ParseKnownHosts([]byte(line))
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = errors.New("no key")
		}
		return knownHost{}, err
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return knownHost{}, errors.New("more than one entry")
	}
	if (marker != "" && gotMarker == markerNone) ||
		(gotMarker != markerNone && gotMarker != markerCertAuthority && gotMarker != markerRevoked) {
		return knownHost{}, fmt.Errorf("unknown marker %q", truncate(marker, 20))
	}
	if _, isCert := key.(*ssh.Certificate); isCert {
		return knownHost{}, errors.New("a certificate is not a host key; use @cert-authority with the key of its authority")
	}
	entry := knownHost{marker: gotMarker, key: key}
	if !bare {
		for _, h := range hosts {
			if h == "" || h == "!" {
				return knownHost{}, errors.New("an empty host pattern")
			}
		}
		entry.patterns = hosts
	}
	return entry, nil
}

// isKeyAlgorithm reports whether s names a public key algorithm, which
// starts a bare key.
func isKeyAlgorithm(s string) bool {
	switch s {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoRSA, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
		ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKECDSA256, ssh.KeyAlgoDSA: //nolint:staticcheck // recognised only to read the line, not accepted below
		return true
	}
	return false
}

// normalize returns the name a known_hosts line uses for an address:
// "host" for port 22, "[host]:port" otherwise.
func normalize(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		host, port = address, "22"
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if port == "22" {
		return host
	}
	return "[" + host + "]:" + port
}

// matches reports whether an entry stands for the host.
func (e *knownHost) matches(host string) bool {
	if e.patterns == nil {
		return true
	}
	matched := false
	for _, p := range e.patterns {
		negated := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		var ok bool
		if strings.HasPrefix(p, "|1|") {
			ok = hashedMatch(p, host)
		} else {
			ok = wildcardMatch(strings.ToLower(p), host)
		}
		if ok && negated {
			return false
		}
		matched = matched || ok
	}
	return matched
}

// hashedMatch checks a hashed host name, "|1|<salt>|<HMAC-SHA1 of the name>".
func hashedMatch(pattern, host string) bool {
	parts := strings.Split(pattern, "|")
	if len(parts) != 4 {
		return false
	}
	salt, err1 := base64.StdEncoding.DecodeString(parts[2])
	sum, err2 := base64.StdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(host))
	return hmac.Equal(mac.Sum(nil), sum)
}

// wildcardMatch matches s against a pattern with "*" (any run of
// characters) and "?" (any one character).
func wildcardMatch(pattern, s string) bool {
	p, i := 0, 0
	star, mark := -1, 0
	for i < len(s) {
		switch {
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == s[i]):
			p++
			i++
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, i
			p++
		case star >= 0:
			p = star + 1
			mark++
			i = mark
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// has reports whether an entry with the marker stands for the host and
// holds the key.
func (k *KnownHosts) has(host, marker string, key ssh.PublicKey) bool {
	want := key.Marshal()
	for i := range k.entries {
		e := &k.entries[i]
		if e.marker == marker && bytes.Equal(e.key.Marshal(), want) && e.matches(host) {
			return true
		}
	}
	return false
}

// HostKeyAlgorithms returns the host key algorithms to ask the server at
// address for, so that it presents a key knownHosts can check: those of
// the keys for the host, and certificates when an authority is known for
// it. It fails when knownHosts holds nothing for the host.
func (k *KnownHosts) HostKeyAlgorithms(address string) ([]string, error) {
	host := normalize(address)
	var certs, plain []string
	add := func(list *[]string, algos ...string) {
		for _, a := range algos {
			if !containsString(*list, a) {
				*list = append(*list, a)
			}
		}
	}
	for i := range k.entries {
		e := &k.entries[i]
		if !e.matches(host) {
			continue
		}
		switch e.marker {
		case markerCertAuthority:
			add(&certs, ssh.CertAlgoED25519v01, ssh.CertAlgoECDSA256v01, ssh.CertAlgoECDSA384v01, ssh.CertAlgoECDSA521v01,
				ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01)
		case markerNone:
			switch t := e.key.Type(); t {
			case ssh.KeyAlgoRSA:
				add(&plain, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
			case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
				add(&plain, t)
			}
		}
	}
	if len(certs)+len(plain) == 0 {
		return nil, fmt.Errorf("knownHosts holds no usable key for %s", host)
	}
	return append(certs, plain...), nil
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// HostKeyCallback returns the check of a server's host key: a key of a
// line for the host, or a certificate for the host signed by an authority
// of a "@cert-authority" line, and neither revoked.
func (k *KnownHosts) HostKeyCallback() ssh.HostKeyCallback {
	return func(address string, remote net.Addr, key ssh.PublicKey) error {
		host := normalize(address)
		checker := &ssh.CertChecker{
			IsHostAuthority: func(authority ssh.PublicKey, _ string) bool {
				return k.has(host, markerCertAuthority, authority) && !k.has(host, markerRevoked, authority)
			},
			IsRevoked: func(cert *ssh.Certificate) bool {
				return k.has(host, markerRevoked, cert.Key) || k.has(host, markerRevoked, cert.SignatureKey)
			},
			HostKeyFallback: func(address string, _ net.Addr, key ssh.PublicKey) error {
				if k.has(host, markerRevoked, key) {
					return &HostKeyError{Address: address, Key: key, Revoked: true}
				}
				if !k.has(host, markerNone, key) {
					return &HostKeyError{Address: address, Key: key}
				}
				return nil
			},
		}
		if err := checker.CheckHostKey(address, remote, key); err != nil {
			if _, ok := errors.AsType[*HostKeyError](err); ok {
				return err
			}
			return fmt.Errorf("the host certificate of %s: %w", address, err)
		}
		return nil
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// Address joins a host and a port.
func Address(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}
