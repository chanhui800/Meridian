//go:build agent

package web

import "embed"

// Agent builds intentionally embed no provider logo assets.
var ProviderLogos embed.FS
