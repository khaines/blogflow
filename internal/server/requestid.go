package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
)

type contextKey string

const requestIDKey contextKey = "request_id"

const requestIDHeader = "X-Request-Id"

// generateUUID returns a new UUID v4 string using crypto/rand.
func generateUUID() (string, error) {
	var uuid [16]byte
	if _, err := rand.Read(uuid[:]); err != nil {
		return "", fmt.Errorf("generating request ID: %w", err)
	}
	// Set version 4 and variant bits per RFC 4122.
	uuid[6] = (uuid[6] & 0x0f) | 0x40
	uuid[8] = (uuid[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		uuid[0:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:16]), nil
}

// isValidRequestID checks that an incoming request ID is safe to propagate.
// It must be 1–128 printable ASCII characters (no control chars or spaces > 127).
func isValidRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// requestIDMiddleware adds a unique request ID to every request.
//
// An incoming X-Request-Id header is adopted only if exactly one value arrived
// and it passes isValidRequestID. In every other case (no header, several header
// lines, an invalid value) a fresh UUID v4 is generated. The middleware does not
// decide trust: inboundTrustMiddleware runs before it and removes the header from
// requests that did not come from a trusted proxy (server.trusted_proxy_cidrs),
// so what is left here is what a listed proxy sent, or nothing.
//
// The ID in use is written back to the request header as well, so a handler that
// reads X-Request-Id and the access log's request_id cannot disagree. It is also
// stored in the request context and set as the response header.
func (s *Server) requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id string
		if incoming := r.Header.Values(requestIDHeader); len(incoming) == 1 && isValidRequestID(incoming[0]) {
			id = incoming[0]
		}
		if id == "" {
			var err error
			id, err = generateUUID()
			if err != nil {
				s.logger.Error("failed to generate request ID", "error", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
		}

		r.Header.Set(requestIDHeader, id)
		ctx := context.WithValue(r.Context(), requestIDKey, id)
		w.Header().Set(requestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequestIDFromContext returns the request ID stored in the context, or "".
func RequestIDFromContext(ctx context.Context) string {
	if id, ok := ctx.Value(requestIDKey).(string); ok {
		return id
	}
	return ""
}
