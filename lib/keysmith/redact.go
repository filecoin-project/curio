package keysmith

import (
	"net/url"
	"strings"
)

// Redact removes FOC grant secrets from s.
// URL userinfo passwords, foc_grant query values, and FOC-Grant scheme tokens are replaced.
// A string with none of those is returned unchanged.
func Redact(s string) string {
	s = redactUserinfoPasswords(s)
	s = redactEncodedGrantQuery(s)
	s = redactAssignment(s, "foc_grant")
	s = redactAssignment(s, "FOC Grant")
	s = redactAssignment(s, "FOC%20Grant")
	s = redactAssignment(s, "FOC+Grant")
	s = redactGrantScheme(s)
	return s
}

// redactUserinfoPasswords replaces the password in any scheme://user:password@ URL.
// A space is kept when it sits inside that userinfo, as in "FOC Grant:secret@host".
func redactUserinfoPasswords(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		j := strings.Index(s[i:], "://")
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		j += i
		b.WriteString(s[i : j+3])
		rest := j + 3
		at, ok := findUserinfoAt(s, rest)
		if !ok {
			i = rest
			continue
		}
		userinfo := s[rest:at]
		colon := strings.IndexByte(userinfo, ':')
		if colon < 0 {
			i = rest
			continue
		}
		b.WriteString(userinfo[:colon+1])
		b.WriteString("***@")
		i = at + 1
	}
	return b.String()
}

// findUserinfoAt returns the index of the userinfo '@' for the URL starting at from.
// from is the first byte after "://". ok is false when that URL has no password.
func findUserinfoAt(s string, from int) (int, bool) {
	sawColon := false
	for i := from; i < len(s); i++ {
		switch s[i] {
		case '@':
			if sawColon {
				return i, true
			}
			return 0, false
		case ':':
			sawColon = true
		case ' ':
			if !userinfoContinues(s, i+1, sawColon) {
				return 0, false
			}
		case '/', '?', '#', '"', '\'', '\n', '\r', '\t', '<', '>':
			return 0, false
		}
	}
	return 0, false
}

// userinfoContinues reports whether text after a space is still the same userinfo.
// sawColon is true when a colon already appeared before that space.
func userinfoContinues(s string, i int, sawColon bool) bool {
	for ; i < len(s); i++ {
		switch s[i] {
		case '@':
			return sawColon
		case ':':
			sawColon = true
		case '/', '?', '#', '"', '\'', '\n', '\r', '\t', '<', '>', ' ':
			return false
		}
	}
	return false
}

// redactEncodedGrantQuery replaces the value of a query key that decodes to foc_grant.
// URL.Query accepts percent-encoded key bytes, so the match is on the decoded key.
// The scan uses the original bytes. The caller passes any log or error text.
func redactEncodedGrantQuery(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			b.WriteString(s[i:])
			break
		}
		eq += i
		keyStart := eq
		for keyStart > i && !isParamBoundary(s[keyStart-1]) {
			keyStart--
		}
		decoded, err := url.QueryUnescape(s[keyStart:eq])
		if err == nil && foldASCII(decoded) == "foc_grant" {
			b.WriteString(s[i : eq+1])
			b.WriteString("***")
			v := eq + 1
			for v < len(s) && !isValueEnd(s[v]) {
				v++
			}
			i = v
			continue
		}
		b.WriteString(s[i : eq+1])
		i = eq + 1
	}
	return b.String()
}

// redactAssignment replaces the value of key= when key starts a parameter.
// key is matched with ASCII case folding against the original bytes.
func redactAssignment(s, key string) string {
	keyEq := foldASCII(key) + "="
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		j := indexFoldASCII(s[i:], keyEq)
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		j += i
		if j > 0 && !isParamBoundary(s[j-1]) {
			b.WriteString(s[i : j+1])
			i = j + 1
			continue
		}
		b.WriteString(s[i : j+len(keyEq)])
		v := j + len(keyEq)
		for v < len(s) && !isValueEnd(s[v]) {
			v++
		}
		b.WriteString("***")
		i = v
	}
	return b.String()
}

// redactGrantScheme replaces the token after an FOC-Grant scheme.
// The scheme is matched with ASCII case folding against the original bytes.
func redactGrantScheme(s string) string {
	const key = "foc-grant"
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		j := indexFoldASCII(s[i:], key)
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		j += i
		if j > 0 && !isParamBoundary(s[j-1]) {
			b.WriteString(s[i : j+1])
			i = j + 1
			continue
		}
		endKey := j + len(key)
		if endKey >= len(s) || !isSpace(s[endKey]) {
			b.WriteString(s[i:endKey])
			i = endKey
			continue
		}
		v := endKey
		for v < len(s) && isSpace(s[v]) {
			v++
		}
		tokenEnd := v
		for tokenEnd < len(s) && isBase64URL(s[tokenEnd]) {
			tokenEnd++
		}
		if tokenEnd == v {
			b.WriteString(s[i:v])
			i = v
			continue
		}
		b.WriteString(s[i:endKey])
		b.WriteString(" ***")
		i = tokenEnd
	}
	return b.String()
}

// indexFoldASCII returns the byte index of lowerNeedle in s.
// A-Z matches a-z. The needle is ASCII, so a match has the same length in s.
// A missing needle returns -1.
func indexFoldASCII(s, lowerNeedle string) int {
	n := len(lowerNeedle)
	if n == 0 || len(s) < n {
		return -1
	}
	for i := 0; i+n <= len(s); i++ {
		if foldASCII(s[i:i+n]) == lowerNeedle {
			return i
		}
	}
	return -1
}

// foldASCII lowercases ASCII A-Z and leaves every other byte unchanged.
// The result has the same length as s.
func foldASCII(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

// isParamBoundary reports whether c can sit immediately before a grant parameter name.
func isParamBoundary(c byte) bool {
	switch c {
	case '?', '&', ' ', '"', '\'', '\n', '\r', '\t', ';', ',', ':', '<', '>', '=':
		return true
	default:
		return false
	}
}

// isValueEnd reports whether c ends a grant parameter value.
func isValueEnd(c byte) bool {
	switch c {
	case '&', '#', ' ', '"', '\'', '\n', '\r', '\t', '<', '>':
		return true
	default:
		return false
	}
}

// isSpace reports whether c is ASCII whitespace that separates an FOC-Grant scheme from its token.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// isBase64URL reports whether c can appear in a base64url grant token.
func isBase64URL(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '='
}
