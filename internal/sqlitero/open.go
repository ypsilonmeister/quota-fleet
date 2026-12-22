// Package sqlitero opens a SQLite database read-only.
package sqlitero

import (
	"database/sql"
	"net/url"

	_ "modernc.org/sqlite"
)

// Open opens path with mode=ro on one connection. queryOnly also sets PRAGMA query_only,
// which a caller that runs VACUUM INTO must leave off.
func Open(path string, queryOnly bool) (*sql.DB, error) {
	query := "mode=ro&_pragma=busy_timeout(5000)"
	if queryOnly {
		query += "&_pragma=query_only(1)"
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: query}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}
