package service

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTwoFactorSendOnceClassifiesFailures(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   error // nil means success; otherwise errors.Is target
		plain  bool  // an error that is none of the sentinels
	}{
		{"success", 200, `{"Status":"Success","Details":"abc"}`, nil, false},
		{"invalid key", 400, `{"Status":"Error","Details":"Invalid API Key"}`, ErrProviderMisconfigured, false},
		{"invalid phone", 400, `{"Status":"Error","Details":"Invalid Phone Number - Check Number Format"}`, ErrInvalidPhone, false},
		{"cloudflare 522", 522, ``, ErrProviderUnavailable, false},
		{"cloudflare 524", 524, `error code: 524`, ErrProviderUnavailable, false},
		{"html 500", 500, `<!DOCTYPE html>`, ErrProviderUnavailable, false},
		{"200 but error status", 200, `{"Status":"Error","Details":"Insufficient balance"}`, nil, true},
		{"other 400", 400, `{"Status":"Error","Details":"Template not found"}`, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			err := (&twoFactorProvider{}).sendOnce(srv.URL)
			switch {
			case tc.want != nil:
				if !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want errors.Is %v", err, tc.want)
				}
			case tc.plain:
				if err == nil || errors.Is(err, ErrInvalidPhone) || errors.Is(err, ErrProviderUnavailable) || errors.Is(err, ErrProviderMisconfigured) {
					t.Fatalf("got %v, want a plain error", err)
				}
			default:
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestSendWithRetryRetriesOnlyUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		first     error
		wantCalls int32
	}{
		{"unavailable is retried", ErrProviderUnavailable, 2},
		{"invalid phone is not", ErrInvalidPhone, 1},
		{"bad key is not", ErrProviderMisconfigured, 1},
		{"success is not", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			_ = sendWithRetry(func() error {
				atomic.AddInt32(&calls, 1)
				return tc.first
			})
			if calls != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestTransportErrorDoesNotLeakTheURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close() // nothing listens any more: the request fails in transport

	err := (&twoFactorProvider{}).sendOnce(srv.URL + "/API/V1/SECRETKEY/SMS/9876543210/1234/tpl")
	if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("got %v, want ErrProviderUnavailable", err)
	}
	for _, secret := range []string{"SECRETKEY", "9876543210", "1234"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks %q: %v", secret, err)
		}
	}
}
