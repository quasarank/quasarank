package domain

import (
	"bytes"
	"strings"
)

// SanitizeNUL removes NUL (0x00) bytes from UTF-8 strings before database
// text/varchar writes while preserving all other valid UTF-8 sequences.
func SanitizeNUL(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}

// SanitizeNULBytes removes NUL (0x00) bytes from a byte slice before
// database text/JSON writes while preserving all other bytes.
func SanitizeNULBytes(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte{0}, nil)
}

// SanitizeNULJSON removes raw NUL (0x00) bytes and unescaped JSON Unicode NUL
// escape sequences (\u0000 / \U0000) before database JSON/JSONB writes so
// payloads never trigger PostgreSQL SQLSTATE 22P05. Escaped literal sequences
// such as \\u0000 (preceded by an odd number of backslashes) are preserved intact.
func SanitizeNULJSON(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	cleaned := SanitizeNULBytes(b)
	if !bytes.ContainsAny(cleaned, `\`) {
		return cleaned
	}

	var out []byte
	backslashes := 0
	for i := 0; i < len(cleaned); {
		c := cleaned[i]
		if c == '\\' {
			if backslashes%2 == 0 && i+6 <= len(cleaned) &&
				(cleaned[i+1] == 'u' || cleaned[i+1] == 'U') &&
				cleaned[i+2] == '0' && cleaned[i+3] == '0' &&
				cleaned[i+4] == '0' && cleaned[i+5] == '0' {
				if out == nil {
					out = make([]byte, 0, len(cleaned))
					out = append(out, cleaned[:i]...)
				}
				i += 6
				backslashes = 0
				continue
			}
			if out != nil {
				out = append(out, c)
			}
			backslashes++
			i++
			continue
		}
		if out != nil {
			out = append(out, c)
		}
		backslashes = 0
		i++
	}
	if out == nil {
		return cleaned
	}
	return out
}
