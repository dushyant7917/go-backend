package truecaller

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fakeDoer struct {
	status int
	body   string
	err    error

	req     *http.Request
	reqBody string
}

func (f *fakeDoer) Do(req *http.Request) (*http.Response, error) {
	f.req = req
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		f.reqBody = string(b)
	}
	if f.err != nil {
		return nil, f.err
	}
	return &http.Response{StatusCode: f.status, Body: io.NopCloser(strings.NewReader(f.body))}, nil
}

func TestExchangeCode(t *testing.T) {
	doer := &fakeDoer{status: 200, body: `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`}
	token, err := (&client{http: doer}).ExchangeCode(context.Background(), "cid", "the code", "ver")
	if err != nil || token != "tok" {
		t.Fatalf("token = %q, err = %v", token, err)
	}
	if doer.req.Method != http.MethodPost || doer.req.URL.String() != "https://oauth-account-noneu.truecaller.com/v1/token" {
		t.Errorf("request = %s %s", doer.req.Method, doer.req.URL)
	}
	if ct := doer.req.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
		t.Errorf("content type = %q", ct)
	}
	if want := "client_id=cid&code=the+code&code_verifier=ver&grant_type=authorization_code"; doer.reqBody != want {
		t.Errorf("body = %q, want %q", doer.reqBody, want)
	}
}

func TestExchangeCodeWithoutAccessToken(t *testing.T) {
	_, err := (&client{http: &fakeDoer{status: 200, body: `{}`}}).ExchangeCode(context.Background(), "cid", "c", "v")
	if err == nil {
		t.Fatal("want an error")
	}
}

func TestUserInfo(t *testing.T) {
	doer := &fakeDoer{status: 200, body: `{"sub":"1","phone_number":"919876543210","phone_number_country_code":"IN","phone_number_verified":true}`}
	info, err := (&client{http: doer}).UserInfo(context.Background(), "tok")
	if err != nil || info.PhoneNumber != "919876543210" || !info.PhoneNumberVerified {
		t.Fatalf("info = %+v, err = %v", info, err)
	}
	if doer.req.Method != http.MethodGet || doer.req.URL.String() != "https://oauth-account-noneu.truecaller.com/v1/userinfo" {
		t.Errorf("request = %s %s", doer.req.Method, doer.req.URL)
	}
	if auth := doer.req.Header.Get("Authorization"); auth != "Bearer tok" {
		t.Errorf("authorization = %q", auth)
	}
}

func TestAPIErrorRedactsWhatWasSent(t *testing.T) {
	doer := &fakeDoer{status: 403, body: `invalid code SECRET-CODE for verifier SECRET-VERIFIER` + strings.Repeat("x", 1000)}
	_, err := (&client{http: doer}).ExchangeCode(context.Background(), "cid", "SECRET-CODE", "SECRET-VERIFIER")

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 403 || apiErr.Op != OpToken {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("secrets leaked: %s", err)
	}
	if len(apiErr.Body) > maxErrorBodyBytes {
		t.Errorf("body not truncated: %d bytes", len(apiErr.Body))
	}
}

func TestTransportError(t *testing.T) {
	cause := errors.New("timeout")
	_, err := (&client{http: &fakeDoer{err: cause}}).UserInfo(context.Background(), "tok")
	if !errors.Is(err, cause) {
		t.Fatalf("err = %v", err)
	}
}
