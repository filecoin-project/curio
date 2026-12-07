package keysmith

import "strings"

// Redact removes FOC grant secrets from s.
// URL userinfo passwords, foc_grant query values, and FOC-Grant scheme tokens are replaced.
// A string with none of those is returned unchanged.
func Redact(s string) string {
	s = redactUserinfoPasswords(s)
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

// redactAssignment replaces the value of key= when key starts a parameter.
func redactAssignment(s, key string) string {
	lower := strings.ToLower(s)
	keyEq := strings.ToLower(key) + "="
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		j := strings.Index(lower[i:], keyEq)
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
func redactGrantScheme(s string) string {
	lower := strings.ToLower(s)
	const key = "foc-grant"
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		j := strings.Index(lower[i:], key)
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
