package config

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/domain"
)

const errDataForSEOLoginPlainMsg = "Enter your plain DataForSEO API login (email) and API password separately in QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD — do not paste a Base64-encoded 'login:password' token or 'Basic ...' header."

func invalidDataForSEOLoginErr() error {
	return fmt.Errorf("%w: %s", domain.ErrValidation, errDataForSEOLoginPlainMsg)
}

// ValidateDataForSEOLogin enforces that QUASARANK_DATAFORSEO_LOGIN contains a plain API login
// rather than an Authorization header or pre-encoded Base64("login:password") token.
// It never echoes the raw or decoded input in returned errors.
func ValidateDataForSEOLogin(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if strings.ContainsAny(raw, "\r\n") {
			return invalidDataForSEOLoginErr()
		}
		return nil
	}
	if strings.ContainsAny(raw, "\r\n") || strings.ContainsRune(trimmed, ':') || strings.HasPrefix(strings.ToLower(trimmed), "basic ") {
		return invalidDataForSEOLoginErr()
	}
	if !strings.Contains(trimmed, "@") {
		decoded, err := base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(trimmed)
		}
		if err == nil && isPrintableASCII(decoded) {
			if idx := bytes.IndexByte(decoded, ':'); idx > 0 && idx < len(decoded)-1 {
				return invalidDataForSEOLoginErr()
			}
		}
	}
	return nil
}

func isPrintableASCII(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for _, c := range b {
		if c < 0x20 || c > 0x7E {
			return false
		}
	}
	return true
}
