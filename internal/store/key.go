package store

import (
	"fmt"
	"strings"
)

// Limits of object keys. They are far below what S3 (1024 bytes) and common
// file systems (255 bytes per name) accept, so a key valid here is valid on
// every destination.
const (
	// MaxKeyLength is the longest accepted key in bytes.
	MaxKeyLength = 900
	// MaxSegmentLength is the longest accepted path segment in bytes.
	MaxSegmentLength = 200
)

// ValidateKey checks an object key: one or more segments separated by "/",
// each made of ASCII letters, digits, ".", "_" and "-", none of them empty,
// "." or "..", and none starting with "-". Keys never start or end with a
// slash. The rule keeps keys safe as file names (no traversal, no hidden
// surprises) and free of characters that S3-compatible servers treat
// differently.
func ValidateKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty", ErrInvalidKey)
	}
	if len(key) > MaxKeyLength {
		return fmt.Errorf("%w: longer than %d bytes", ErrInvalidKey, MaxKeyLength)
	}
	for seg := range strings.SplitSeq(key, "/") {
		if err := validateSegment(seg); err != nil {
			return fmt.Errorf("%w: %q: %w", ErrInvalidKey, key, err)
		}
	}
	return nil
}

// ValidatePrefix checks a prefix: empty (the root) or a valid key.
func ValidatePrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	return ValidateKey(prefix)
}

func validateSegment(seg string) error {
	switch {
	case seg == "":
		return fmt.Errorf("empty path segment")
	case seg == "." || seg == "..":
		return fmt.Errorf("path segment %q", seg)
	case len(seg) > MaxSegmentLength:
		return fmt.Errorf("path segment longer than %d bytes", MaxSegmentLength)
	case seg[0] == '-':
		return fmt.Errorf("path segment starts with '-'")
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return fmt.Errorf("character %q is not allowed", c)
		}
	}
	return nil
}

// Join joins key segments with "/", skipping empty ones.
func Join(parts ...string) string {
	nonEmpty := parts[:0:0]
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, "/")
}

// Below reports whether key lies below prefix: prefix is empty, or key
// starts with prefix followed by a slash.
func Below(key, prefix string) bool {
	if prefix == "" {
		return true
	}
	return strings.HasPrefix(key, prefix+"/")
}
