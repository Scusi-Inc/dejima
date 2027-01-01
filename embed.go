// Package dejima holds build-time embedded assets shared by the binaries.
package dejima

import "embed"

// IslandImageFS is the island image build context — the image/ directory of
// this source tree — embedded so dejimad can (re)build dejima/island:latest
// on demand without a source checkout on the host (`dejima image build`).
//
//go:embed all:image
var IslandImageFS embed.FS

// MobileWebFS is the phone client — the web/ directory of this source tree —
// embedded so dejimad serves it itself. That choice is the whole design: the
// client is same-origin with the API, so it inherits the listener's existing
// trust (socket perms, tailnet pinning) and needs no second auth system, no
// CORS, and no separate host to keep running.
//
// No build step on purpose. Anything needing a toolchain would have to be
// built and committed, and would go stale silently the first time somebody
// changed a source file and did not rerun it.
//
//go:embed all:web
var MobileWebFS embed.FS
