package store

import (
	"errors"
	"path"
	"strings"
	"testing"
)

func TestValidateKeyAcceptsLayoutKeys(t *testing.T) {
	for _, key := range []string{
		"a",
		"kbo-backup.json",
		"backups/nightly-20261201020000/kbo-backup.json",
		"backups/nightly/volumes/shop/data-postgres-0/data.tar.zst.00000",
		"backups/a.b_c-d/etcd/snapshot.db.zst.00012",
		"clusters/production/backups/x/manifests/artifact.json",
		strings.Repeat("a", MaxSegmentLength),
	} {
		if err := ValidateKey(key); err != nil {
			t.Errorf("ValidateKey(%q) = %v, want nil", key, err)
		}
	}
}

func TestValidateKeyRefusesUnsafeKeys(t *testing.T) {
	cases := map[string]string{
		"empty":                      "",
		"leading slash":              "/backups/x",
		"trailing slash":             "backups/x/",
		"double slash":               "backups//x",
		"dot segment":                "backups/./x",
		"parent segment":             "backups/../x",
		"parent segment at the end":  "backups/x/..",
		"only parent":                "..",
		"backslash":                  `backups\x`,
		"space":                      "backups/my backup",
		"percent escape":             "backups/%2e%2e/x",
		"null byte":                  "backups/x\x00y",
		"newline":                    "backups/x\ny",
		"non-ASCII letter":           "backups/yedek-ü",
		"colon":                      "backups/c:x",
		"asterisk":                   "backups/*",
		"question mark":              "backups/x?versionId=1",
		"segment starting with dash": "backups/-rf",
		"segment too long":           "backups/" + strings.Repeat("a", MaxSegmentLength+1),
		"key too long":               strings.Repeat("abcdefghi/", MaxKeyLength/10) + "x",
	}
	for name, key := range cases {
		err := ValidateKey(key)
		if !errors.Is(err, ErrInvalidKey) {
			t.Errorf("%s: ValidateKey(%q) = %v, want ErrInvalidKey", name, key, err)
		}
	}
}

func TestValidatePrefixAcceptsTheRoot(t *testing.T) {
	if err := ValidatePrefix(""); err != nil {
		t.Fatalf("ValidatePrefix(\"\") = %v, want nil", err)
	}
	if err := ValidatePrefix("backups/x"); err != nil {
		t.Fatalf("ValidatePrefix(backups/x) = %v, want nil", err)
	}
	if err := ValidatePrefix("backups/"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("ValidatePrefix(backups/) = %v, want ErrInvalidKey", err)
	}
}

func TestJoinSkipsEmptyParts(t *testing.T) {
	cases := []struct {
		parts []string
		want  string
	}{
		{[]string{"backups", "x", "kbo-backup.json"}, "backups/x/kbo-backup.json"},
		{[]string{"", "backups", "", "x"}, "backups/x"},
		{[]string{"", ""}, ""},
		{nil, ""},
	}
	for _, tc := range cases {
		if got := Join(tc.parts...); got != tc.want {
			t.Errorf("Join(%q) = %q, want %q", tc.parts, got, tc.want)
		}
	}
}

func TestBelow(t *testing.T) {
	cases := []struct {
		key, prefix string
		want        bool
	}{
		{"backups/x/a", "backups/x", true},
		{"backups/x/a", "", true},
		{"backups/x", "backups/x", false},
		{"backups/xy/a", "backups/x", false},
		{"backups", "backups/x", false},
	}
	for _, tc := range cases {
		if got := Below(tc.key, tc.prefix); got != tc.want {
			t.Errorf("Below(%q, %q) = %v, want %v", tc.key, tc.prefix, got, tc.want)
		}
	}
}

// FuzzValidateKey checks the property the file store relies on: a key that
// passes validation is already a clean relative path that stays inside the
// directory it is joined to.
func FuzzValidateKey(f *testing.F) {
	for _, seed := range []string{
		"backups/x/kbo-backup.json", "", "/", "..", "a/../b", "a//b", "a/./b", "a\\b",
		"a/b/", "/a/b", "a\x00b", "%2e%2e/a", "a/..b", "a/b..", "...", "a/.../b", "-a", "a/-b",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, key string) {
		if ValidateKey(key) != nil {
			return
		}
		if cleaned := path.Clean(key); cleaned != key {
			t.Fatalf("valid key %q is not clean (%q)", key, cleaned)
		}
		if path.IsAbs(key) || strings.HasPrefix(key, "../") || key == ".." {
			t.Fatalf("valid key %q escapes its root", key)
		}
		if joined := path.Join("/root", key); !strings.HasPrefix(joined, "/root/") {
			t.Fatalf("valid key %q joins to %q, outside the root", key, joined)
		}
		if strings.ContainsAny(key, "\\\x00 \t\r\n") {
			t.Fatalf("valid key %q holds an unsafe character", key)
		}
	})
}
