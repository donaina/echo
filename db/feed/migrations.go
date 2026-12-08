// Package feed holds the back-office projection's migrations.
package feed

import "embed"

// Migrations is the feed service's migration filesystem.
//
//go:embed migrations/*.sql
var Migrations embed.FS
