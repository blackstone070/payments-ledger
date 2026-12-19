// Package migrations embeds the SQL schema into the binary, so a deployed
// server can never be separated from the schema version it expects.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
