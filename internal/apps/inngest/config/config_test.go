package config

import "testing"

// A client must use its own app's keys and never the global INNGEST_* env vars, or one app's events (or its signature
// check) could end up on another app's Inngest account.
func TestNewClientIgnoresGlobalEnv(t *testing.T) {
	t.Setenv("INNGEST_EVENT_KEY", "global-event")
	t.Setenv("INNGEST_SIGNING_KEY", "global-signing")
	t.Setenv("INNGEST_SIGNING_KEY_FALLBACK", "global-fallback")

	for _, creds := range []Credentials{
		{AppID: "app-a", EventKey: "event-a", SigningKey: "signing-a"},
		{AppID: "app-b", EventKey: "event-b", SigningKey: "signing-b"},
	} {
		client, err := NewClient(creds)
		if err != nil {
			t.Fatal(err)
		}
		o := client.Options()
		if client.AppID() != creds.AppID || o.EventKey == nil || *o.EventKey != creds.EventKey ||
			o.SigningKey == nil || *o.SigningKey != creds.SigningKey {
			t.Errorf("%s: client does not use the app's own credentials: %+v", creds.AppID, o)
		}
		if o.SigningKeyFallback == nil || *o.SigningKeyFallback != "" {
			t.Errorf("%s: the fallback key must be pinned to empty, not read from the env", creds.AppID)
		}
	}
}
