// Package migrations embeds the golang-migrate SQL files into the binary,
// so `datahub migrate` works from anywhere (host, docker) without extra tooling.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
