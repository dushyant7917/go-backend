// Package truecaller is a small HTTP client for the backend half of Truecaller's OAuth (PKCE) login: exchange the
// authorization code the mobile SDK got for an access token, then read the user's profile with it.
package truecaller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go-backend/pkg/utils"
)

const (
	baseURL = "https://oauth-account-noneu.truecaller.com"

	// The app's user is waiting on a login screen and can fall back to OTP, so give up early. Calls are never retried:
	// an authorization code is single use.
	requestTimeout = 10 * time.Second

	maxResponseBytes  = 64 << 10
	maxErrorBodyBytes = 500
)

// Operations, as reported in APIError.Op.
const (
	OpToken    = "token"
	OpUserInfo = "userinfo"
)

// UserInfo is the part of the profile we use.
type UserInfo struct {
	// PhoneNumber is the dialling code and the national number together, e.g. "919876543210".
	PhoneNumber         string `json:"phone_number"`
	PhoneNumberVerified bool   `json:"phone_number_verified"`
}

// APIError is a non-2xx answer from Truecaller. Body never contains the code, verifier or token that was sent.
type APIError struct {
	Op         string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("truecaller %s: status %d: %s", e.Op, e.StatusCode, e.Body)
}

// Client talks to Truecaller. The client id is per app, so it is passed with each exchange.
type Client interface {
	ExchangeCode(ctx context.Context, clientID, code, codeVerifier string) (accessToken string, err error)
	UserInfo(ctx context.Context, accessToken string) (UserInfo, error)
}

// httpDoer is the subset of *http.Client we need; it lets tests inject a transport.
type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

type client struct {
	http httpDoer
}

// New builds the production Client.
func New() Client {
	return &client{http: &http.Client{Timeout: requestTimeout}}
}

func (c *client) ExchangeCode(ctx context.Context, clientID, code, codeVerifier string) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	form.Set("code", code)
	form.Set("code_verifier", codeVerifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := c.do(req, OpToken, &out, code, codeVerifier); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("truecaller token: response had no access_token")
	}
	return out.AccessToken, nil
}

func (c *client) UserInfo(ctx context.Context, accessToken string) (UserInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/userinfo", nil)
	if err != nil {
		return UserInfo{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	var out UserInfo
	if err := c.do(req, OpUserInfo, &out, accessToken); err != nil {
		return UserInfo{}, err
	}
	return out, nil
}

// do sends the request and decodes a 2xx JSON body into out. secrets are removed from an error body before it is kept,
// because errors end up in logs and Sentry.
func (c *client) do(req *http.Request, op string, out interface{}, secrets ...string) error {
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("truecaller %s: %w", op, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("truecaller %s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body := string(raw)
		for _, s := range secrets {
			if s != "" {
				body = strings.ReplaceAll(body, s, "[redacted]")
			}
		}
		return &APIError{Op: op, StatusCode: resp.StatusCode, Body: utils.Truncate(body, maxErrorBodyBytes)}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("truecaller %s: decode response: %w", op, err)
	}
	return nil
}
