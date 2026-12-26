// Package config holds the per-app Inngest credentials (table inngest_configs) and the one place an Inngest client is built.
package config

import (
	"errors"

	"github.com/inngest/inngestgo"
)

// ErrNotFound means the app has no active Inngest config in this environment.
var ErrNotFound = errors.New("inngest config not found")

// Credentials are one app's decrypted Inngest account credentials.
type Credentials struct {
	AppID      string
	EventKey   string // sends events (crons, scripts)
	SigningKey string // verifies calls from Inngest (server)
}

// NewClient is the only place an Inngest client is built. It always sets the event and signing key from the app's own
// config: left nil, the SDK would read the global INNGEST_EVENT_KEY / INNGEST_SIGNING_KEY / INNGEST_SIGNING_KEY_FALLBACK
// env vars and one app's events could silently go to another app's Inngest account. The fallback key is set to empty for
// the same reason: an app has no fallback, and a stray env var must not give every app the same one.
func NewClient(creds Credentials) (inngestgo.Client, error) {
	noFallback := ""
	return inngestgo.NewClient(inngestgo.ClientOpts{
		AppID:              creds.AppID,
		EventKey:           &creds.EventKey,
		SigningKey:         &creds.SigningKey,
		SigningKeyFallback: &noFallback,
	})
}
