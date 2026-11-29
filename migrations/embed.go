package migrations

import (
	"embed"
	"io/fs"
)

// FS embeds all PostgreSQL public-schema SQL migration files.
//
//go:embed *.sql
var FS embed.FS

// PostgresFS is an explicit alias of FS for PostgreSQL migrations.
var PostgresFS embed.FS = FS

//go:embed sqlite/*.sql
var sqliteRawFS embed.FS

// SQLiteFS exposes embedded SQLite SQL migration files rooted at sqlite/.
var SQLiteFS fs.FS = mustSubFS(sqliteRawFS, "sqlite")

func mustSubFS(src fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(src, dir)
	if err != nil {
		panic("migrations: sub fs " + dir + ": " + err.Error())
	}
	return sub
}
