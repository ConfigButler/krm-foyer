package kubeapi

import "strings"

// NonCanonical says why one path segment is not in its single canonical form, or
// returns "" when it is. Canonical means: not empty, not a dot segment, only
// characters RFC 3986 allows unencoded in a segment, percent-encoding with upper-case hex
// only for characters that need it, and nothing a less strict server reads as a dot segment. An encoded "/" needs no rule of
// its own: "/" is never unreserved, but it is refused because it would split the
// segment for the API server and not for this check.
func NonCanonical(s string) string {
	switch s {
	case "":
		return "empty segment (repeated or trailing slash)"
	case ".", "..":
		return "dot segment"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '%' {
			if !pchar(c) {
				return "character that must be percent-encoded"
			}
			continue
		}
		if i+2 >= len(s) || !upperHex(s[i+1]) || !upperHex(s[i+2]) {
			return "malformed or lower-case percent-encoding"
		}
		decoded := unhex(s[i+1])<<4 | unhex(s[i+2])
		if decoded == '/' {
			return "encoded slash"
		}
		if unreserved(decoded) {
			return "percent-encoding of a character that needs none"
		}
		i += 2
	}
	if readAsDots(s) {
		return "segment that a server may read as a dot segment"
	}
	return ""
}

// readAsDots reports whether a server less strict than RFC 3986 could find a dot segment
// in s: one that decodes more than once, takes "\" for "/", or drops what follows a ";".
// The API server is not one, but a front that has it at a path of its host might be, and
// there a dot segment leads to its neighbour. Nothing but the dots is refused: RBAC allows
// a name with "\" or ";" in it.
func readAsDots(s string) bool {
	// Decoded until nothing is left to decode, in one pass: a layer at a time would let a
	// long "%252525..." cost the square of its length.
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		b = append(b, s[i])
		for n := len(b); n >= 3 && b[n-3] == '%' && hex(b[n-2]) && hex(b[n-1]); n = len(b) {
			b = append(b[:n-3], unhex(b[n-2])<<4|unhex(b[n-1]))
		}
	}
	for _, part := range strings.FieldsFunc(string(b), func(r rune) bool { return r == '/' || r == '\\' }) {
		if name, _, _ := strings.Cut(part, ";"); name == "." || name == ".." {
			return true
		}
	}
	return false
}

func unreserved(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// pchar reports whether c may appear unencoded in a path segment (RFC 3986:
// unreserved, sub-delims, ":" and "@").
func pchar(c byte) bool {
	return unreserved(c) || strings.IndexByte("!$&'()*+,;=:@", c) >= 0
}

func upperHex(c byte) bool { return '0' <= c && c <= '9' || 'A' <= c && c <= 'F' }

func hex(c byte) bool { return upperHex(c) || 'a' <= c && c <= 'f' }

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}
