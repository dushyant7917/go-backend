package service

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"go-backend/internal/apps/inngest/config"
	"go-backend/internal/apps/inngest/config/models"
	"go-backend/internal/apps/inngest/config/repository"
)

func TestMain(m *testing.M) {
	os.Setenv("ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef")
	os.Exit(m.Run())
}

type fakeRepo struct {
	rows map[string]*models.Config // app + "/" + environment
}

func (f *fakeRepo) Create(c *models.Config) error {
	key := c.AppName + "/" + c.Environment
	if _, ok := f.rows[key]; ok {
		return repository.ErrDuplicate
	}
	f.rows[key] = c
	return nil
}

func (f *fakeRepo) FindActive(app, env string) (*models.Config, error) {
	c, ok := f.rows[app+"/"+env]
	if !ok || !c.IsActive {
		return nil, config.ErrNotFound
	}
	return c, nil
}

func newService() (Service, *fakeRepo) {
	repo := &fakeRepo{rows: map[string]*models.Config{}}
	return New(repo), repo
}

var req = models.CreateConfigRequest{AppName: "Sanskaar", Environment: "prod", AppID: "sanskaar-app", EventKey: "event-secret", SigningKey: "signkey-secret"}

func TestCreateEncryptsKeysAndHidesThemFromJSON(t *testing.T) {
	svc, repo := newService()
	created, err := svc.CreateConfig(req)
	if err != nil {
		t.Fatal(err)
	}

	stored := repo.rows["Sanskaar/prod"]
	if stored.EventKey == req.EventKey || stored.SigningKey == req.SigningKey || stored.EventKey == "" || stored.SigningKey == "" {
		t.Fatalf("keys must be stored encrypted, got %q / %q", stored.EventKey, stored.SigningKey)
	}
	if !stored.IsActive {
		t.Error("a config is active by default")
	}

	body, err := json.Marshal(created)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{req.EventKey, req.SigningKey, stored.EventKey, stored.SigningKey} {
		if strings.Contains(string(body), secret) {
			t.Errorf("response leaks a key: %s", body)
		}
	}
	if !strings.Contains(string(body), req.AppID) {
		t.Errorf("response should show the app id: %s", body)
	}
}

func TestCreateRejectsDuplicate(t *testing.T) {
	svc, _ := newService()
	if _, err := svc.CreateConfig(req); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateConfig(req); !errors.Is(err, repository.ErrDuplicate) {
		t.Fatalf("want ErrDuplicate, got %v", err)
	}
}

func TestGetCredentialsRoundTrip(t *testing.T) {
	svc, _ := newService()
	if _, err := svc.CreateConfig(req); err != nil {
		t.Fatal(err)
	}
	creds, err := svc.GetCredentials("Sanskaar", "prod")
	if err != nil {
		t.Fatal(err)
	}
	if *creds != (config.Credentials{AppID: "sanskaar-app", EventKey: "event-secret", SigningKey: "signkey-secret"}) {
		t.Errorf("got %+v", *creds)
	}
}

func TestGetCredentialsNotFoundIsDistinctFromFailure(t *testing.T) {
	svc, repo := newService()
	if _, err := svc.GetCredentials("Sanskaar", "prod"); !errors.Is(err, config.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}

	// a row that cannot be decrypted (wrong ENCRYPTION_KEY, damaged value) is a failure, not "not found"
	repo.rows["Sanskaar/prod"] = &models.Config{AppName: "Sanskaar", Environment: "prod", AppID: "x", EventKey: "not-ciphertext", SigningKey: "not-ciphertext", IsActive: true}
	_, err := svc.GetCredentials("Sanskaar", "prod")
	if err == nil || errors.Is(err, config.ErrNotFound) {
		t.Fatalf("want a decrypt error, got %v", err)
	}
}

func TestInactiveConfigIsNotUsed(t *testing.T) {
	svc, _ := newService()
	off := false
	r := req
	r.IsActive = &off
	if _, err := svc.CreateConfig(r); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetCredentials("Sanskaar", "prod"); !errors.Is(err, config.ErrNotFound) {
		t.Fatalf("want ErrNotFound for an inactive config, got %v", err)
	}
}
