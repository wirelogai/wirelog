// Package public holds the files browsers load: the browser client, styles,
// fonts, and scripts.
package public

import "embed"

// Files are built into the binary.
//
//go:embed *.css *.js *.json *.txt fonts logo
var Files embed.FS
