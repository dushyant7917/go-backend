package handler

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"go-backend/internal/apps/truecaller/service"
	"go-backend/internal/common/response"
	"go-backend/pkg/truecaller"

	"github.com/getsentry/sentry-go"
	sentrygin "github.com/getsentry/sentry-go/gin"
	"github.com/gin-gonic/gin"
)

// Every failure is logged with its app. Only 5xx responses are reported, and never with the request body: the authorization code and verifier are in it, and
// the Sentry middleware would otherwise attach it.
func TestVerifyFailureReporting(t *testing.T) {
	tests := []struct {
		name   string
		client fakeClient
		status int
		events int
	}{
		{name: "code refused", client: fakeClient{tokenErr: apiErr(truecaller.OpToken, 403)}, status: 401},
		{name: "openid scope missing", client: fakeClient{userInfoErr: apiErr(truecaller.OpUserInfo, 422)}, status: 422},
		{name: "no phone scope", client: fakeClient{info: truecaller.UserInfo{PhoneNumberVerified: true}}, status: 422},
		{name: "rate limited", client: fakeClient{tokenErr: apiErr(truecaller.OpToken, 429)}, status: 429},
		{name: "truecaller down", client: fakeClient{tokenErr: apiErr(truecaller.OpToken, 503)}, status: 502, events: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Only the request data is checked: the rest of an event quotes source lines, including this test's own.
			var bodies []string
			var logged bytes.Buffer
			body := `{"app_name":"App","authorization_code":"c","code_verifier":"v"}`
			w := verifyWithSentry(t, context.Background(), &tt.client, body, &logged, func(e *sentry.Event) { bodies = append(bodies, e.Request.Data) })

			if w.Code != tt.status || len(bodies) != tt.events {
				t.Fatalf("status = %d, want %d; Sentry events = %d, want %d", w.Code, tt.status, len(bodies), tt.events)
			}
			if line := logged.String(); !strings.Contains(line, `app "App"`) {
				t.Errorf("failure not logged with its app: %q", line)
			}
			for _, b := range bodies {
				if b != "" {
					t.Errorf("request body sent to Sentry: %s", b)
				}
			}
		})
	}
}

// The app hanging up mid-verify is not a Truecaller outage: 499, logged, never sent to Sentry. The same cancellation
// with the request still alive stays a 502 and is reported.
func TestVerifyClientGoneIsNotReported(t *testing.T) {
	for name, tc := range map[string]struct {
		ctxDone bool
		status  int
		events  int
	}{"client hung up": {true, response.StatusClientClosedRequest, 0}, "request alive": {false, http.StatusBadGateway, 1}} {
		t.Run(name, func(t *testing.T) {
			events := 0
			ctx, cancel := context.WithCancel(context.Background())
			if tc.ctxDone {
				cancel()
			}
			defer cancel()
			body := `{"app_name":"App","authorization_code":"c","code_verifier":"v"}`
			w := verifyWithSentry(t, ctx, &fakeClient{tokenErr: context.Canceled}, body, &bytes.Buffer{}, func(*sentry.Event) { events++ })

			if w.Code != tc.status || events != tc.events {
				t.Fatalf("status = %d, want %d; Sentry events = %d, want %d", w.Code, tc.status, events, tc.events)
			}
		})
	}
}

// verifyWithSentry posts body to /truecaller/verify under ctx with a Sentry hub whose events go to onEvent (and are
// dropped), and returns the response. Everything the handler logs is written to logged.
func verifyWithSentry(t *testing.T, ctx context.Context, client *fakeClient, body string, logged *bytes.Buffer, onEvent func(*sentry.Event)) *httptest.ResponseRecorder {
	t.Helper()
	sentryClient, err := sentry.NewClient(sentry.ClientOptions{
		BeforeSend: func(e *sentry.Event, _ *sentry.EventHint) *sentry.Event { onEvent(e); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	log.SetOutput(logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(sentrygin.New(sentrygin.Options{Repanic: true}))
	RegisterRoutes(router.Group("/api/v1"), New(service.New(&fakeRepo{}, client, "prod")))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/truecaller/verify", strings.NewReader(body))
	req = req.WithContext(sentry.SetHubOnContext(ctx, sentry.NewHub(sentryClient, sentry.NewScope())))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}
