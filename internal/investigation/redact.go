package investigation

import (
	"regexp"
	"strings"
)

// Redaction kinds, used in the "[REDACTED:<kind>]" marker and in counts.
const (
	redactSecret     = "secret"
	redactCredential = "credential"
	redactJWT        = "jwt"
	redactEmail      = "email"
	redactCard       = "card"
)

// redactRule replaces every match of re. A rule with a replace function
// decides per match (e.g. a Luhn check) and returns ok=false to keep it.
type redactRule struct {
	kind    string
	re      *regexp.Regexp
	replace func(match string) (string, bool)
}

// Rules run in order: the specific patterns (JWT, credentials inside URLs)
// before the broad ones, so a JWT is reported as "jwt", not as a secret.
//
// This is heuristic, not a guarantee: it can miss a secret in an unusual
// format, and it can redact harmless text that looks like one. It errs
// towards redacting; a redacted harmless value costs little evidence.
var redactRules = []redactRule{
	{kind: redactJWT, re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`)},
	{
		// user:password@ in a URL; keeps the scheme so the line still reads.
		kind: redactCredential,
		re:   regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/@:]+:[^\s/@]+@`),
		replace: func(m string) (string, bool) {
			scheme, _, _ := strings.Cut(m, "://")
			return scheme + "://[REDACTED:credential]@", true
		},
	},
	{
		// Authorization header values: keep the scheme word.
		kind: redactCredential,
		re:   regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`),
		replace: func(m string) (string, bool) {
			scheme, _, _ := strings.Cut(m, " ")
			return scheme + " [REDACTED:credential]", true
		},
	},
	{
		// password=x, "api_key": "x", token: x ... keeps the key, quotes kept.
		// "authorization" is left to the bearer rule and to sensitiveKeys:
		// here it would redact the scheme word ("Authorization: Bearer").
		kind: redactSecret,
		re: regexp.MustCompile(`(?i)(?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key)` +
			`"?\s*[:=]\s*(?:"[^"]*"|[^\s,;&"}]+)`),
		replace: func(m string) (string, bool) {
			i := strings.IndexAny(m, ":=")
			val := strings.TrimLeft(m[i+1:], " \t")
			head := m[:len(m)-len(val)] // key, separator and spacing as written
			if strings.Contains(val, "[REDACTED:") {
				return "", false // an earlier rule already took it
			}
			if strings.HasPrefix(val, `"`) {
				return head + `"[REDACTED:secret]"`, true
			}
			return head + "[REDACTED:secret]", true
		},
	},
	{kind: redactEmail, re: regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)},
	{
		// 13-19 digits, optionally grouped by spaces or dashes, starting
		// with a card-network digit (2-6). The Luhn check keeps most order
		// numbers and timestamps (nanosecond Unix times start with 1).
		kind: redactCard,
		re:   regexp.MustCompile(`\b[2-6](?:[ -]?\d){12,18}\b`),
		replace: func(m string) (string, bool) {
			if !luhn(m) {
				return "", false
			}
			return "[REDACTED:card]", true
		},
	},
}

// sensitiveKeys: a log field whose name contains one of these (after
// lower-casing and removing _ - .) has its whole value redacted.
var sensitiveKeys = []string{
	"password", "passwd", "secret", "token", "authorization", "cookie",
	"apikey", "accesskey", "privatekey", "cvv", "cardnumber", "ssn",
}

func sensitiveKey(key string) bool {
	k := strings.NewReplacer("_", "", "-", "", ".", "").Replace(strings.ToLower(key))
	for _, s := range sensitiveKeys {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// redactText applies every rule to s and adds what it replaced to counts.
func redactText(s string, counts map[string]int) string {
	for _, r := range redactRules {
		s = r.re.ReplaceAllStringFunc(s, func(m string) string {
			out, ok := "[REDACTED:"+r.kind+"]", true
			if r.replace != nil {
				out, ok = r.replace(m)
			}
			if !ok {
				return m
			}
			counts[r.kind]++
			return out
		})
	}
	return s
}

// luhn reports whether the digits in s pass the Luhn checksum that card
// numbers carry. Non-digit separators are ignored.
func luhn(s string) bool {
	sum, n := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if n%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		n++
	}
	return n >= 13 && sum%10 == 0
}
