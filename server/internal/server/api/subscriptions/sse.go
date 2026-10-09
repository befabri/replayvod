package subscriptions

import (
	"net/http"
	"strings"

	"github.com/befabri/replayvod/server/internal/server/api/connlimit"
	"github.com/befabri/replayvod/server/internal/server/api/middleware"
	"github.com/befabri/trpcgo"
)

// LimitSSE counts subscriptions streamed over SSE against the WebSocket
// connection allowance, so switching transports does not lift a user's limit.
// identify binds the session user without rejecting the request: every
// subscription procedure turns away a caller without one before streaming.
// basePath is the path the tRPC handler serves.
func (h *Handler) LimitSSE(basePath string, identify func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	prefix := strings.TrimSuffix(basePath, "/") + "/"
	return func(next http.Handler) http.Handler {
		admit := identify(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if middleware.GetUser(r.Context()) == nil {
				next.ServeHTTP(w, r)
				return
			}
			release, ok := h.limits.Admit(w, connlimit.UserKey(r.Context()))
			if !ok {
				return
			}
			defer release()
			next.ServeHTTP(w, r)
		}))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if h.streamsOverSSE(r, prefix) {
				admit.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// streamsOverSSE mirrors trpcgo's dispatch, which streams only a single,
// unbatched call to a subscription procedure and rejects batched ones.
func (h *Handler) streamsOverSSE(r *http.Request, prefix string) bool {
	if r.URL.Query().Get("batch") == "1" {
		return false
	}
	path, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok {
		return false
	}
	proc, ok := h.procedures.Lookup(path)
	return ok && proc.Type() == trpcgo.ProcedureSubscription
}
