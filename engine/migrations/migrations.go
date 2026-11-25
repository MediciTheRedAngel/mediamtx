// Package migrations holds the database schema changes as numbered SQL files.
//
// To change the schema, add a new file: 0002_what_it_does.sql, 0003_..., and so on.
// Never edit or delete a file that has already been applied: engine-agent refuses
// to start if an applied file changed (its checksum no longer matches).
package migrations

import "embed"

// FS contains every *.sql file in this folder, compiled into the binary.
//
//go:embed *.sql
var FS embed.FS
