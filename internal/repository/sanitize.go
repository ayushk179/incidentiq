package repository

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Postgres text and jsonb cannot hold the NUL character (U+0000): an insert
// containing one fails with SQLSTATE 22021 or 22P05. Log lines and model
// output are outside our control and can contain it, and without these
// helpers such a result could never be stored: the job would spend its LLM
// calls on every attempt and then fail. NUL carries no meaning in a report,
// so it is removed at the storage boundary.

// pgSafeText removes NUL characters from s.
func pgSafeText(s string) string {
	if !strings.ContainsRune(s, 0) {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

// pgSafeTexts applies pgSafeText to every element, copying only if needed.
func pgSafeTexts(ss []string) []string {
	for i, s := range ss {
		if strings.ContainsRune(s, 0) {
			out := make([]string, len(ss))
			copy(out, ss[:i])
			for j := i; j < len(ss); j++ {
				out[j] = pgSafeText(ss[j])
			}
			return out
		}
	}
	return ss
}

// pgSafeJSON removes NUL characters from the strings of a JSON document.
// encoding/json writes NUL as the escape \u0000; an escaped backslash
// followed by "u0000" (\\u0000) is ordinary text and is kept.
func pgSafeJSON(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte(`\u0000`)) {
		return raw
	}
	out := make([]byte, 0, len(raw))
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case !inString:
			if c == '"' {
				inString = true
			}
		case c == '"':
			inString = false
		case c == '\\' && i+1 < len(raw):
			if bytes.HasPrefix(raw[i+1:], []byte("u0000")) {
				i += 5 // drop the whole escape
				continue
			}
			out = append(out, c, raw[i+1]) // keep any other escape as a pair
			i++
			continue
		}
		out = append(out, c)
	}
	return out
}
