package handler

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-backend/internal/apps/otp/models"
	"go-backend/internal/apps/otp/service"

	"github.com/gin-gonic/gin"
)

type fakePhoneOTPService struct{ err error }

func (f fakePhoneOTPService) CreateOrUpdateOTP(models.CreatePhoneOTPRequest) (*models.PhoneOTPResponse, error) {
	return nil, f.err
}

func (f fakePhoneOTPService) VerifyOTP(models.VerifyPhoneOTPRequest) (*models.VerifyPhoneOTPResponse, error) {
	return nil, f.err
}

// The apps show the error text to the user, so no provider text may reach it.
func TestPhoneOTPHandlerErrorsAreFixedMessages(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const vendorText = "2Factor API returned status 400: Invalid API Key SECRET"

	cases := []struct {
		name       string
		path       string
		err        error
		wantStatus int
	}{
		{"invalid phone", "/send", fmt.Errorf("failed to send OTP: %w: %s", service.ErrInvalidPhone, vendorText), http.StatusBadRequest},
		{"unavailable", "/send", fmt.Errorf("failed to send OTP: %w: %s", service.ErrProviderUnavailable, vendorText), http.StatusServiceUnavailable},
		{"bad key", "/send", fmt.Errorf("failed to send OTP: %w: %s", service.ErrProviderMisconfigured, vendorText), http.StatusInternalServerError},
		{"unknown", "/send", errors.New(vendorText), http.StatusInternalServerError},
		{"verify db error", "/verify", errors.New("connection refused to db.internal:5432"), http.StatusInternalServerError},
		{"verify not found", "/verify", errors.New("otp not found"), http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewPhoneOTPHandler(fakePhoneOTPService{err: tc.err})
			r := gin.New()
			r.POST("/send", h.CreateOrUpdateOTP)
			r.POST("/verify", h.VerifyOTP)

			body := `{"app_name":"A","country_code":"91","phone":"9876543210","value":"1234"}`
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.wantStatus, w.Body.String())
			}
			for _, leak := range []string{"2Factor", "SECRET", "db.internal"} {
				if strings.Contains(w.Body.String(), leak) {
					t.Fatalf("response leaks %q: %s", leak, w.Body.String())
				}
			}
		})
	}
}
