package testutil

import (
	"fmt"
	"net/url"
	"strings"
)

// RequireTestDatabaseURL verifies that dsn is a PostgreSQL URL targeting a
// database whose name ends with "_test". It panics without logging credentials
// if validation fails.
func RequireTestDatabaseURL(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		panic("testutil: invalid test database URL (failed to parse DSN)")
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "postgres" && scheme != "postgresql" {
		panic(fmt.Sprintf("testutil: invalid test database URL scheme %q (expected postgres or postgresql)", u.Scheme))
	}

	dbName := strings.TrimPrefix(u.Path, "/")
	if !isValidTestDBName(dbName) {
		panic(fmt.Sprintf("testutil: refusing test database %q (database name must end with _test)", dbName))
	}

	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		panic("testutil: invalid test database URL (failed to parse query parameters)")
	}
	for k, vals := range q {
		lowerKey := strings.ToLower(k)
		if lowerKey != "dbname" && lowerKey != "database" {
			continue
		}
		for _, v := range vals {
			if !isValidTestDBName(v) {
				panic(fmt.Sprintf("testutil: refusing test database query override %s=%q (database name must end with _test)", k, v))
			}
		}
	}

	return dsn
}

func isValidTestDBName(name string) bool {
	return name != "" && !strings.Contains(name, "/") && name != "_test" && strings.HasSuffix(name, "_test")
}
