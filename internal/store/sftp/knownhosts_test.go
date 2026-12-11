package sftp

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // the hash of hashed known_hosts names
	"encoding/base64"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func newSigner(t testing.TB) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func authorized(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func hashed(host string) string {
	salt := make([]byte, 20)
	_, _ = rand.Read(salt)
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(host))
	return "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

var remote = &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 22}

func TestKnownHostsAcceptsTheKeysOfTheHost(t *testing.T) {
	key := newSigner(t).PublicKey()
	cases := map[string]struct {
		line, address string
	}{
		"a bare key":                    {authorized(key), "files.example.com:22"},
		"a bare key with a comment":     {authorized(key) + " backup server", "files.example.com:2222"},
		"the host name":                 {"files.example.com " + authorized(key), "files.example.com:22"},
		"the name in another case":      {"Files.Example.COM " + authorized(key), "files.example.com:22"},
		"one of several names":          {"other,files.example.com,192.0.2.1 " + authorized(key), "files.example.com:22"},
		"another port":                  {"[files.example.com]:2222 " + authorized(key), "files.example.com:2222"},
		"a wildcard":                    {"*.example.com " + authorized(key), "files.example.com:22"},
		"a question mark":               {"files?.example.com " + authorized(key), "files1.example.com:22"},
		"a hashed name":                 {hashed("files.example.com") + " " + authorized(key), "files.example.com:22"},
		"a hashed name with a port":     {hashed("[files.example.com]:2222") + " " + authorized(key), "files.example.com:2222"},
		"an IPv6 address":               {"[2001:db8::1]:2222 " + authorized(key), "[2001:db8::1]:2222"},
		"after comments and empty line": {"# pinned\n\n" + "files.example.com " + authorized(key) + "\r\n", "files.example.com:22"},
	}
	for name, c := range cases {
		known, err := ParseKnownHosts(c.line)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if err := known.HostKeyCallback()(c.address, remote, key); err != nil {
			t.Errorf("%s: the key is refused: %v", name, err)
		}
		if algos, err := known.HostKeyAlgorithms(c.address); err != nil || !slices.Equal(algos, []string{ssh.KeyAlgoED25519}) {
			t.Errorf("%s: HostKeyAlgorithms = %v, %v", name, algos, err)
		}
	}
}

func TestKnownHostsRefusesOtherKeysAndHosts(t *testing.T) {
	key, other := newSigner(t).PublicKey(), newSigner(t).PublicKey()
	cases := map[string]struct {
		lines, address string
		key            ssh.PublicKey
	}{
		"another key":                 {authorized(key), "files.example.com:22", other},
		"another host":                {"files.example.com " + authorized(key), "evil.example.com:22", key},
		"another port":                {"files.example.com " + authorized(key), "files.example.com:2222", key},
		"a negated host":              {"*.example.com,!files.example.com " + authorized(key), "files.example.com:22", key},
		"a hashed name of another":    {hashed("other.example.com") + " " + authorized(key), "files.example.com:22", key},
		"a revoked key":               {authorized(key) + "\n@revoked * " + authorized(key), "files.example.com:22", key},
		"a key that only signs certs": {"@cert-authority * " + authorized(key), "files.example.com:22", key},
	}
	for name, c := range cases {
		known, err := ParseKnownHosts(c.lines)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		err = known.HostKeyCallback()(c.address, remote, c.key)
		if _, ok := errors.AsType[*HostKeyError](err); !ok {
			t.Errorf("%s: callback = %v, want a HostKeyError", name, err)
		}
	}
}

func TestKnownHostsChecksHostCertificates(t *testing.T) {
	ca, host := newSigner(t), newSigner(t)
	certificate := func(principals []string, signer ssh.Signer, validFor time.Duration) *ssh.Certificate {
		cert := &ssh.Certificate{
			Key: host.PublicKey(), CertType: ssh.HostCert, ValidPrincipals: principals,
			ValidAfter: uint64(time.Now().Add(-time.Hour).Unix()), ValidBefore: uint64(time.Now().Add(validFor).Unix()),
		}
		if err := cert.SignCert(rand.Reader, signer); err != nil {
			t.Fatal(err)
		}
		return cert
	}
	known, err := ParseKnownHosts("@cert-authority *.example.com " + authorized(ca.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	callback := known.HostKeyCallback()
	if err := callback("files.example.com:22", remote, certificate([]string{"files.example.com"}, ca, time.Hour)); err != nil {
		t.Errorf("a certificate of the authority is refused: %v", err)
	}
	if algos, _ := known.HostKeyAlgorithms("files.example.com:22"); len(algos) == 0 || !strings.Contains(algos[0], "cert") {
		t.Errorf("HostKeyAlgorithms = %v, want certificates", algos)
	}
	for name, cert := range map[string]*ssh.Certificate{
		"another principal": certificate([]string{"other.example.com"}, ca, time.Hour),
		"another authority": certificate([]string{"files.example.com"}, newSigner(t), time.Hour),
		"an expired one":    certificate([]string{"files.example.com"}, ca, -time.Minute),
	} {
		if err := callback("files.example.com:22", remote, cert); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	revoked, err := ParseKnownHosts("@cert-authority * " + authorized(ca.PublicKey()) + "\n@revoked * " + authorized(host.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	if err := revoked.HostKeyCallback()("files.example.com:22", remote, certificate([]string{"files.example.com"}, ca, time.Hour)); err == nil {
		t.Error("a certificate of a revoked key is accepted")
	}
}

func TestParseKnownHostsRefusesBrokenLines(t *testing.T) {
	key := authorized(newSigner(t).PublicKey())
	for name, text := range map[string]string{
		"nothing":            "",
		"only comments":      "# nothing here\n\n",
		"a broken key":       "files.example.com ssh-ed25519 AAAAnotbase64",
		"a single word":      "files.example.com",
		"an unknown marker":  "@trusted files.example.com " + key,
		"an empty marker":    "@ files.example.com " + key,
		"an empty pattern":   "files.example.com,, " + key,
		"a mismatching type": "files.example.com ssh-rsa " + key[len("ssh-ed25519 "):],
	} {
		if _, err := ParseKnownHosts(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ParseKnownHosts(strings.Repeat(key+"\n", maxKnownHosts+1)); err == nil {
		t.Error("too many lines are accepted")
	}
}

func TestHostKeyAlgorithmsNeedAKeyForTheHost(t *testing.T) {
	known, err := ParseKnownHosts("other.example.com " + authorized(newSigner(t).PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := known.HostKeyAlgorithms("files.example.com:22"); err == nil {
		t.Error("HostKeyAlgorithms succeeded without a key for the host")
	}
}

func TestWildcardMatch(t *testing.T) {
	for _, c := range []struct {
		pattern, s string
		want       bool
	}{
		{"*", "anything", true},
		{"*.example.com", "a.b.example.com", true},
		{"*.example.com", "example.com", false},
		{"a?c", "abc", true},
		{"a?c", "ac", false},
		{"[*]:2222", "[files]:2222", true},
		{"**x", "x", true},
		{"a*b*c", "aXbYbZc", true},
		{"a*b*c", "aXbYbZ", false},
	} {
		if got := wildcardMatch(c.pattern, c.s); got != c.want {
			t.Errorf("wildcardMatch(%q, %q) = %v, want %v", c.pattern, c.s, got, c.want)
		}
	}
}

// FuzzParseKnownHosts parses knownHosts settings and checks keys with
// them: neither may panic.
func FuzzParseKnownHosts(f *testing.F) {
	key := authorized(newSigner(f).PublicKey())
	f.Add("files.example.com " + key)
	f.Add(key)
	f.Add("@cert-authority *.example.com,!x " + key + "\n@revoked * " + key)
	f.Add(hashed("files.example.com") + " " + key)
	f.Add("[files.example.com]:2222,*?* " + key)
	probe := newSigner(f).PublicKey()
	f.Fuzz(func(t *testing.T, text string) {
		known, err := ParseKnownHosts(text)
		if err != nil {
			return
		}
		_, _ = known.HostKeyAlgorithms("files.example.com:2222")
		_ = known.HostKeyCallback()("files.example.com:22", remote, probe)
	})
}
