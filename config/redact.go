package config

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

func isASCIIWord(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

// libpqPassword is the regexp keyword matcher. Unicode case folding can change
// a keyword's byte length, which the byte scanner cannot model, so any input
// holding a non-ASCII byte uses it.
var libpqPassword = regexp.MustCompile(`(?i)\b((?:ssl|pg)?password|passwd|auth)\s*=\s*`)

// findLibpqPassword locates the next password-like keyword assignment.
// ASCII input uses the byte scanner; a non-ASCII byte falls back to the regexp.
func findLibpqPassword(s string) (start, keyEnd, valStart int, ok bool) {
	if hasNonASCII(s) {
		loc := libpqPassword.FindStringSubmatchIndex(s)
		if loc == nil {
			return 0, 0, 0, false
		}
		return loc[0], loc[3], loc[1], true
	}
	const minKeyLen = len("auth")
	for i := 0; i+minKeyLen <= len(s); i++ {
		if i > 0 && isASCIIWord(s[i-1]) {
			continue
		}
		kStart := i
		kEnd := i
		switch s[i] {
		case 'a', 'A':
			if i+4 <= len(s) && strings.EqualFold(s[i:i+4], "auth") {
				kEnd = i + 4
			}
		case 'p', 'P':
			switch {
			case i+10 <= len(s) && strings.EqualFold(s[i:i+10], "pgpassword"):
				kEnd = i + 10
			case i+8 <= len(s) && strings.EqualFold(s[i:i+8], "password"):
				kEnd = i + 8
			case i+6 <= len(s) && strings.EqualFold(s[i:i+6], "passwd"):
				kEnd = i + 6
			}
		case 's', 'S':
			if i+11 <= len(s) && strings.EqualFold(s[i:i+11], "sslpassword") {
				kEnd = i + 11
			}
		}
		if kEnd == kStart {
			continue
		}
		j := kEnd
		for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\r' || s[j] == '\n' || s[j] == '\f') {
			j++
		}
		if j >= len(s) || s[j] != '=' {
			continue
		}
		j++
		for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\r' || s[j] == '\n' || s[j] == '\f') {
			j++
		}
		return kStart, kEnd, j, true
	}
	return 0, 0, 0, false
}

// isDSNSecretParam reports whether a URL query or fragment parameter carries a secret.
func isDSNSecretParam(key string) bool {
	if hasNonASCII(key) {
		key = strings.ToLower(key)
	}
	switch len(key) {
	case 4:
		return strings.EqualFold(key, "auth")
	case 5:
		return strings.EqualFold(key, "token")
	case 6:
		return strings.EqualFold(key, "apikey") || strings.EqualFold(key, "secret") || strings.EqualFold(key, "passwd")
	case 7:
		return strings.EqualFold(key, "api_key") || strings.EqualFold(key, "api-key")
	case 8:
		return strings.EqualFold(key, "password") || strings.EqualFold(key, "id_token")
	case 10:
		return strings.EqualFold(key, "auth_token") || strings.EqualFold(key, "auth-token") || strings.EqualFold(key, "pgpassword")
	case 11:
		return strings.EqualFold(key, "sslpassword")
	case 12:
		return strings.EqualFold(key, "access_token") || strings.EqualFold(key, "access-token")
	case 13:
		return strings.EqualFold(key, "refresh_token") || strings.EqualFold(key, "client_secret") || strings.EqualFold(key, "client-secret")
	default:
		return false
	}
}

// redactKeywordPasswords consumes escaped characters as part of the password,
// including escaped whitespace and quotes. An unterminated quoted value consumes
// the rest of the input: malformed configuration must not reveal its secret.
func redactKeywordPasswords(dsn string) string {
	start, keyEnd, i, ok := findLibpqPassword(dsn)
	if !ok {
		return dsn
	}
	var out strings.Builder
	out.Grow(len(dsn))
	for {
		out.WriteString(dsn[:start])
		key := dsn[start:keyEnd]
		if hasNonASCII(key) {
			out.WriteString(strings.ToLower(key) + "=****")
		} else {
			switch keyEnd - start {
			case len("pgpassword"):
				out.WriteString("pgpassword=****")
			case len("sslpassword"):
				out.WriteString("sslpassword=****")
			case len("passwd"):
				out.WriteString("passwd=****")
			case len("auth"):
				out.WriteString("auth=****")
			default:
				out.WriteString("password=****")
			}
		}
		var quote byte
		if i < len(dsn) && (dsn[i] == '\'' || dsn[i] == '"') {
			quote = dsn[i]
			i++
		}
		for i < len(dsn) {
			c := dsn[i]
			if c == '\\' {
				i++
				if i < len(dsn) {
					i++
				}
				continue
			}
			if quote != 0 {
				i++
				if c == quote {
					break
				}
			} else if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\v' || c == '\f' {
				break
			} else {
				i++
			}
		}
		dsn = dsn[i:]
		start, keyEnd, i, ok = findLibpqPassword(dsn)
		if !ok {
			out.WriteString(dsn)
			return out.String()
		}
	}
}

// hasSplitUserinfoPassword reports whether a raw '@' landed outside the
// userinfo. url.Parse puts it in Path, RawQuery or Fragment when a password
// contains an unencoded '#', '/' or '?'. Any such '@' fails closed.
func hasSplitUserinfoPassword(u *url.URL) bool {
	return strings.IndexByte(u.Fragment, '@') >= 0 ||
		strings.IndexByte(u.Path, '@') >= 0 ||
		strings.IndexByte(u.RawQuery, '@') >= 0
}

// redactParams masks the values of the secret parameters of an escaped k=v list.
// A key that does not decode is taken as a secret.
func redactParams(raw string) string {
	var out strings.Builder
	out.Grow(len(raw))
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i < len(raw) && raw[i] != '&' && raw[i] != ';' {
			continue
		}
		p := raw[start:i]
		key, _, _ := strings.Cut(p, "=")
		if k, err := url.QueryUnescape(key); err != nil || isDSNSecretParam(k) {
			out.WriteString(key + "=****")
		} else {
			out.WriteString(p)
		}
		if i < len(raw) {
			out.WriteByte(raw[i])
		}
		start = i + 1
	}
	return out.String()
}

// Redact is a log-safe view of a PostgreSQL DSN, or of another URL. It masks
// URL userinfo passwords, a userinfo without a password (a token in the user
// part cannot be told apart from a user name), secret query and fragment
// values, and libpq password keywords including sslpassword, pgpassword,
// passwd and auth. A malformed postgres URL, a split userinfo password and a
// query that does not parse fail closed instead of returning the raw secret.
func Redact(dsn string) string {
	if strings.TrimSpace(dsn) == "" {
		return dsn
	}
	if u, err := url.Parse(dsn); err == nil && u.Scheme != "" {
		if u.Opaque != "" {
			return u.Scheme + ":[redacted]"
		}
		if u.Scheme == "postgres" || u.Scheme == "postgresql" {
			if u.Port() != "" {
				if _, err := strconv.Atoi(u.Port()); err != nil {
					return "postgres://[redacted]"
				}
			}
		}
		if hasSplitUserinfoPassword(u) {
			if u.Scheme == "postgres" || u.Scheme == "postgresql" {
				return "postgres://[redacted]"
			}
			return u.Scheme + "://[redacted]"
		}
		if u.User != nil {
			if _, hasPw := u.User.Password(); hasPw {
				u.User = url.UserPassword(u.User.Username(), "****")
			} else if u.User.Username() != "" {
				u.User = url.User("****")
			}
		}
		fragment := u.EscapedFragment()
		u.Fragment, u.RawFragment = "", ""
		if u.RawQuery != "" {
			q, qerr := url.ParseQuery(u.RawQuery)
			if qerr != nil {
				if u.Scheme == "postgres" || u.Scheme == "postgresql" {
					return "postgres://[redacted]"
				}
				return u.Scheme + "://[redacted]"
			}
			masked := false
			for k := range q {
				if isDSNSecretParam(k) {
					q[k] = []string{"****"}
					masked = true
				}
			}
			if masked {
				u.RawQuery = q.Encode()
			}
		}
		if fragment != "" {
			return u.String() + "#" + redactParams(fragment)
		}
		return u.String()
	}
	if i := strings.Index(dsn, "://"); i >= 0 {
		if at := strings.LastIndexByte(dsn, '@'); at > i {
			if c := strings.IndexByte(dsn[i+3:at], ':'); c >= 0 {
				dsn = dsn[:i+3+c+1] + "****" + dsn[at:]
			} else if !strings.ContainsAny(dsn[i+3:at], "/?#") {
				dsn = dsn[:i+3] + "****" + dsn[at:]
			}
		}
	}
	trimmed := strings.TrimSpace(dsn)
	if len(trimmed) >= len("postgres://") && (strings.EqualFold(trimmed[:len("postgres://")], "postgres://") ||
		(len(trimmed) >= len("postgresql://") && strings.EqualFold(trimmed[:len("postgresql://")], "postgresql://"))) {
		return "postgres://[redacted]"
	}
	return redactKeywordPasswords(dsn)
}
