package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Errors a provider wraps (with %w) so the handler can pick a status and a message without reading the vendor's text.
var (
	// ErrInvalidPhone: the provider refused the number itself. The caller's input is wrong, not our service.
	ErrInvalidPhone = errors.New("invalid phone number")
	// ErrProviderUnavailable: a 5xx, a gateway timeout or no answer. Trying again later may work.
	ErrProviderUnavailable = errors.New("sms provider unavailable")
	// ErrProviderMisconfigured: the provider rejected our credentials. Nothing the caller can do; we must be told.
	ErrProviderMisconfigured = errors.New("sms provider rejected our credentials")
)

// Each attempt is bounded so a stalled provider cannot hold the request open: two attempts and the pause between
// them stay under the 20 s timeout of the apps.
const (
	providerAttemptTimeout = 8 * time.Second
	providerRetryDelay     = 300 * time.Millisecond
)

var providerHTTPClient = &http.Client{Timeout: providerAttemptTimeout}

// withoutURL drops the request URL from a transport error. net/http puts the whole URL in its message, and both
// providers carry the API key (and the phone number and OTP) in it; the error goes to logs and Sentry.
func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
	}
	return err
}

// providerGet makes one GET and returns the status and body. A failure in transport (timeout, refused, reset) comes back
// as ErrProviderUnavailable, with the URL removed.
func providerGet(vendor, reqURL string) (int, []byte, error) {
	resp, err := providerHTTPClient.Get(reqURL)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: failed to send OTP via %s: %v", ErrProviderUnavailable, vendor, withoutURL(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body, nil
}

// statusError is the error for a response that was not a success. sentinel is what the caller recognised in it (nil if
// nothing); a 5xx the caller did not recognise means the provider is unavailable.
func statusError(vendor string, status int, body []byte, sentinel error) error {
	if sentinel == nil && status >= 500 {
		sentinel = ErrProviderUnavailable
	}
	if sentinel == nil {
		return fmt.Errorf("%s API returned status %d: %s", vendor, status, string(body))
	}
	return fmt.Errorf("%w: %s API returned status %d: %s", sentinel, vendor, status, string(body))
}

// sendWithRetry runs send and, only when the provider was unavailable (not for a bad number or key), runs it once more.
// A repeat is safe: it sends the same OTP value.
func sendWithRetry(send func() error) error {
	err := send()
	if errors.Is(err, ErrProviderUnavailable) {
		time.Sleep(providerRetryDelay)
		err = send()
	}
	return err
}

// OTPProvider defines the interface for sending OTP via SMS
type OTPProvider interface {
	SendOTP(countryCode, phone, appName, otpValue string) error
}

// noOpProvider skips OTP sending (for local environment)
type noOpProvider struct{}

func (n *noOpProvider) SendOTP(countryCode, phone, appName, otpValue string) error {
	fmt.Printf("[OTP NoOp] Skipping SMS for %s%s, OTP: %s, App: %s\n", countryCode, phone, otpValue, appName)
	return nil
}

// NewNoOpProvider creates a no-op OTP provider
func NewNoOpProvider() OTPProvider {
	return &noOpProvider{}
}

// authKeyProvider sends OTP via AuthKey.io API
type authKeyProvider struct {
	authKey    string
	templateID string
}

func (a *authKeyProvider) SendOTP(countryCode, phone, appName, otpValue string) error {
	baseURL := "https://api.authkey.io/request"
	params := url.Values{}
	params.Add("authkey", a.authKey)
	params.Add("mobile", phone)
	params.Add("country_code", countryCode)
	params.Add("sid", a.templateID)
	params.Add("company", appName)
	params.Add("otp", otpValue)

	reqURL := fmt.Sprintf("%s?%s", baseURL, params.Encode())
	err := sendWithRetry(func() error {
		status, body, err := providerGet("AuthKey", reqURL)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return statusError("AuthKey", status, body, nil)
		}
		return nil
	})
	if err != nil {
		return err
	}

	fmt.Printf("[OTP AuthKey] Sent OTP to %s%s\n", countryCode, phone)
	return nil
}

// NewAuthKeyProvider creates an AuthKey.io OTP provider
func NewAuthKeyProvider(authKey, templateID string) OTPProvider {
	return &authKeyProvider{
		authKey:    authKey,
		templateID: templateID,
	}
}

// twoFactorProvider sends OTP via 2factor.in API
type twoFactorProvider struct {
	apiKey       string
	templateName string
}

func (t *twoFactorProvider) SendOTP(countryCode, phone, _ /* appName */, otpValue string) error {
	reqURL := fmt.Sprintf("https://2factor.in/API/V1/%s/SMS/%s/%s/%s",
		url.PathEscape(t.apiKey),
		url.PathEscape(phone),
		url.PathEscape(otpValue),
		url.PathEscape(t.templateName),
	)

	if err := sendWithRetry(func() error { return t.sendOnce(reqURL) }); err != nil {
		return err
	}

	fmt.Printf("[OTP 2Factor] Sent OTP to %s%s\n", countryCode, phone)
	return nil
}

// sendOnce makes one request and sorts a failure into the sentinel errors above. The vendor's own text stays in the
// message for logs and Sentry; it is never shown to the app.
func (t *twoFactorProvider) sendOnce(reqURL string) error {
	status, body, err := providerGet("2Factor", reqURL)
	if err != nil {
		return err
	}

	// 2Factor answers a refused request with HTTP 400 and {"Status":"Error","Details":"..."}, and a Cloudflare 5xx
	// (500, 522, 524) with an HTML page or a bare code when it is down. Success is HTTP 200 with Status "Success".
	var result struct {
		Status  string `json:"Status"`
		Details string `json:"Details"`
	}
	parsed := json.Unmarshal(body, &result) == nil
	if status == http.StatusOK && parsed && result.Status == "Success" {
		return nil
	}

	var sentinel error
	if parsed {
		switch details := strings.ToLower(result.Details); {
		case strings.Contains(details, "invalid api key"):
			sentinel = ErrProviderMisconfigured
		case strings.Contains(details, "invalid phone number"):
			sentinel = ErrInvalidPhone
		}
	}
	return statusError("2Factor", status, body, sentinel)
}

// NewTwoFactorProvider creates a 2factor.in OTP provider.
// templateName is the SMS template registered in your 2Factor account.
func NewTwoFactorProvider(apiKey, templateName string) OTPProvider {
	return &twoFactorProvider{
		apiKey:       apiKey,
		templateName: templateName,
	}
}
