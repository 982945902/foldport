// Package experiments ships the paired evaluation runner with the CLI.
package experiments

import "embed"

//go:embed fold_paired.py paired_transport.py fold_cache.py
var Paired embed.FS
