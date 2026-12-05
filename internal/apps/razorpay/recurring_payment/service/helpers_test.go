package service

import (
	"errors"
	"strings"
	"testing"
	"time"

	clientModels "go-backend/internal/apps/razorpay/config/models"
	razorpayConfigRepository "go-backend/internal/apps/razorpay/config/repository"
	userModels "go-backend/internal/apps/user/models"
	"go-backend/internal/common/billingwindow"

	"gorm.io/gorm"
)

func ptr(s string) *string { return &s }

func TestUserContact(t *testing.T) {
	email, contact, err := userContact(&userModels.User{Email: ptr("a@b.com"), CountryCode: ptr("91"), Phone: ptr("9876543210")})
	if err != nil || email != "a@b.com" || contact != "+919876543210" {
		t.Fatalf("got (%q, %q, %v)", email, contact, err)
	}
	if _, contact, err = userContact(&userModels.User{Email: ptr("a@b.com"), CountryCode: ptr("+91"), Phone: ptr("9876543210")}); err != nil || contact != "+919876543210" {
		t.Fatalf("a country code stored with + gives (%q, %v)", contact, err)
	}
	for _, c := range []struct {
		name string
		user *userModels.User
		want string
	}{
		{"no email", &userModels.User{CountryCode: ptr("91"), Phone: ptr("1")}, "user email is required"},
		{"empty email", &userModels.User{Email: ptr(""), CountryCode: ptr("91"), Phone: ptr("1")}, "user email is required"},
		{"no country code", &userModels.User{Email: ptr("a@b.com"), Phone: ptr("1")}, "user country_code is required"},
		{"no phone", &userModels.User{Email: ptr("a@b.com"), CountryCode: ptr("91")}, "user phone is required"},
	} {
		if _, _, err := userContact(c.user); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

func TestValidateAuthorizationTerms(t *testing.T) {
	soon := time.Now().UTC().Add(time.Hour)
	later := time.Now().UTC().Add(billingwindow.MinAuthLead + time.Hour)
	if err := validateAuthorizationTerms(soon, 100, 29900); err == nil || !strings.Contains(err.Error(), "start_at must be at least") {
		t.Fatalf("a start_at that is too soon must be rejected, got %v", err)
	}
	if err := validateAuthorizationTerms(later, 30000, 29900); err == nil || !strings.Contains(err.Error(), "cannot be greater than max_amount") {
		t.Fatalf("an authorization above the max must be rejected, got %v", err)
	}
	if err := validateAuthorizationTerms(later, 29900, 29900); err != nil {
		t.Fatalf("an authorization equal to the max is allowed, got %v", err)
	}
}

type fakeConfigRepo struct {
	razorpayConfigRepository.RazorpayConfigRepository
	cfg *clientModels.RazorpayConfig
	err error
}

func (f fakeConfigRepo) FindByAppNameAndEnv(string, string) (*clientModels.RazorpayConfig, error) {
	return f.cfg, f.err
}

func TestActiveConfig(t *testing.T) {
	newSvc := func(cfg *clientModels.RazorpayConfig, err error) *recurringPaymentService {
		return &recurringPaymentService{configRepo: fakeConfigRepo{cfg: cfg, err: err}, configCache: map[string]*clientModels.RazorpayConfig{}}
	}
	if cfg, err := newSvc(&clientModels.RazorpayConfig{IsActive: true}, nil).activeConfig("app"); err != nil || cfg == nil {
		t.Fatalf("an active config must be returned, got (%v, %v)", cfg, err)
	}
	if _, err := newSvc(&clientModels.RazorpayConfig{IsActive: false}, nil).activeConfig("app"); err == nil || err.Error() != "razorpay config is not active" {
		t.Fatalf("got %v", err)
	}
	if _, err := newSvc(nil, gorm.ErrRecordNotFound).activeConfig("app"); err == nil || !errors.Is(err, gorm.ErrRecordNotFound) || !strings.Contains(err.Error(), "failed to find razorpay config") {
		t.Fatalf("got %v", err)
	}
}
