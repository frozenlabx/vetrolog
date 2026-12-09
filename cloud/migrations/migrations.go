// Package migrations embeds the API's SQL migrations (NNNN_name.sql).
// Append new files; never edit one that has been deployed.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
