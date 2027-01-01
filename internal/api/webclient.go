package api

import (
	"net/http"
	"sync"

	"github.com/aoos/dejima/internal/webui"
)

// The phone client is built once and reused: fs.Sub and the FileServer are
// cheap but not free, and these two routes are polled every few seconds.
var (
	webClientOnce sync.Once
	webClient     http.Handler
)

// handleWebClient serves the embedded mobile web client under /app.
//
// Deliberately thin. Everything the client shows comes from the same /v1
// endpoints the TUI uses — there is no parallel read path to drift out of
// step, which is the failure this repo keeps finding in two clients that
// answer the same question differently.
func (s *Server) handleWebClient(w http.ResponseWriter, r *http.Request) {
	webClientOnce.Do(func() { webClient = webui.Handler() })
	webClient.ServeHTTP(w, r)
}
