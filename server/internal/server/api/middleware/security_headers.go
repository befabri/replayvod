package middleware

import "net/http"

// SecurityHeaders forbids framing and MIME sniffing and keeps URLs out of
// cross-origin Referer headers on every response. HSTS is left to the TLS
// terminator.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		// no-referrer would make browsers send Origin: null on same-origin form posts.
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}
