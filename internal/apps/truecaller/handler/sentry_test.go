package handler

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"go-backend/internal/apps/truecaller/service"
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
			sentryClient, err := sentry.NewClient(sentry.ClientOptions{
				BeforeSend: func(e *sentry.Event, _ *sentry.EventHint) *sentry.Event {
					bodies = append(bodies, e.Request.Data)
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.Use(sentrygin.New(sentrygin.Options{Repanic: true}))
			RegisterRoutes(router.Group("/api/v1"), New(service.New(&fakeRepo{}, &tt.client, "prod")))

			body := `{"app_name":"App","authorization_code":"c","code_verifier":"v"}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/truecaller/verify", strings.NewReader(body))
			req = req.WithContext(sentry.SetHubOnContext(req.Context(), sentry.NewHub(sentryClient, sentry.NewScope())))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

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
