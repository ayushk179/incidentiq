package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
)

const clientIDKey contextKey = "client_id"

// maxAPIKeyLen bounds what is hashed; real keys are about 50 characters.
const maxAPIKeyLen = 256

// ClientIDFromContext returns the client authenticated by RequireAPIKey,
// or "" when authentication is disabled or the route is not protected.
func ClientIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(clientIDKey).(string)
	return id
}

// HashAPIKey is how keys are stored: hex SHA-256. A fast hash is enough
// because keys are 256 random bits; slow hashes (bcrypt, argon2) exist for
// low-entropy human passwords, which can be guessed.
func HashAPIKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// RequireAPIKey admits requests carrying "Authorization: Bearer <key>"
// whose hash is in keys (hash -> client ID); others get 401.
//
// The lookup is a map access on the hash, not a constant-time compare: a
// timing difference could at most reveal a prefix of a SHA-256 output,
// which says nothing about any key, since a caller cannot choose inputs
// that produce a wanted hash prefix.
func RequireAPIKey(keys map[string]string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key, ok := bearerToken(r.Header.Get("Authorization"))
			client := ""
			if ok {
				client, ok = keys[HashAPIKey(key)]
			}
			if !ok {
				// One answer for missing and wrong keys: no hint for guessing.
				w.Header().Set("WWW-Authenticate", `Bearer realm="incidentiq"`)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"UNAUTHORIZED","message":"missing or invalid API key"}}` + "\n"))
				return
			}
			if info, ok := r.Context().Value(requestInfoKey).(*requestInfo); ok {
				info.clientID = client
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientIDKey, client)))
		})
	}
}

// bearerToken parses "Bearer <token>" (scheme case-insensitive, RFC 9110).
func bearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	token = strings.TrimSpace(token)
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || len(token) > maxAPIKeyLen {
		return "", false
	}
	return token, true
}
