//go:build !agent

package web

import "embed"

//go:embed provider-logos
var ProviderLogos embed.FS
