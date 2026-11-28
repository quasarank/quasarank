package migrations

import "embed"

// FS embeds all public-schema SQL migration files.
//
//go:embed *.sql
var FS embed.FS
