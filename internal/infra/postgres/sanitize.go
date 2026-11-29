package postgres

import "github.com/quasarank/quasarank/internal/domain"

// SanitizeNUL delegates to domain.SanitizeNUL.
func SanitizeNUL(s string) string {
	return domain.SanitizeNUL(s)
}

// SanitizeNULBytes delegates to domain.SanitizeNULBytes.
func SanitizeNULBytes(b []byte) []byte {
	return domain.SanitizeNULBytes(b)
}

// SanitizeNULJSON delegates to domain.SanitizeNULJSON.
func SanitizeNULJSON(b []byte) []byte {
	return domain.SanitizeNULJSON(b)
}
