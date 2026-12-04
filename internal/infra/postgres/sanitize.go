package postgres

import "github.com/quasarank/quasarank/internal/domain"

// SanitizeNUL delegates to domain.SanitizeNUL.
func SanitizeNUL(s string) string {
	return domain.SanitizeNUL(s)
}

// SanitizeNULJSON delegates to domain.SanitizeNULJSON.
func SanitizeNULJSON(b []byte) []byte {
	return domain.SanitizeNULJSON(b)
}
