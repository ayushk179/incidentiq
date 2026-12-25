// Command apikey generates an API key for IncidentIQ. The key is printed
// once for the client; the server is configured with its hash only.
//
//	go run ./cmd/apikey -client ops-bot
//	go run ./cmd/apikey -client local -env >> .env   (what `make dev-key` does)
package main

import (
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"os"
	"regexp"

	"github.com/ayushk179/incidentiq/internal/middleware"
)

func main() {
	client := flag.String("client", "", "client ID the key belongs to (A-Z a-z 0-9 . _ -)")
	envFormat := flag.Bool("env", false, "print .env lines (IQ_API_KEY for curl, API_KEYS for the server) instead of instructions")
	flag.Parse()
	if !regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`).MatchString(*client) {
		fmt.Fprintln(os.Stderr, "usage: apikey -client <name>   (1-64 of A-Z a-z 0-9 . _ -)")
		os.Exit(2)
	}
	// 32 random bytes = 256 bits; the "iq_" prefix makes a leaked key easy
	// to recognise in secret scanners and logs.
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		fmt.Fprintln(os.Stderr, "apikey:", err)
		os.Exit(1)
	}
	key := "iq_" + base64.RawURLEncoding.EncodeToString(b)
	if *envFormat {
		fmt.Printf("# API key for local development (%s). IQ_API_KEY is the client's copy;\n", *client)
		fmt.Printf("# the server reads only the hash in API_KEYS.\nIQ_API_KEY=%s\nAPI_KEYS=%s:%s\n",
			key, *client, middleware.HashAPIKey(key))
		return
	}
	fmt.Printf("API key for %s (give it to the client; it is not stored anywhere):\n  %s\n\n", *client, key)
	fmt.Printf("Server config (append to API_KEYS, comma-separated):\n  %s:%s\n", *client, middleware.HashAPIKey(key))
}
