package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-backend/internal/apps/truecaller/models"
	"go-backend/internal/apps/truecaller/repository"
	"go-backend/internal/apps/truecaller/service"
	"go-backend/pkg/truecaller"

	"github.com/gin-gonic/gin"
)

type fakeRepo struct {
	created   *models.Config
	createErr error
	findErr   error
}

func (f *fakeRepo) Create(config *models.Config) error {
	f.created = config
	return f.createErr
}

func (f *fakeRepo) FindActive(appName, environment string) (*models.Config, error) {
	if f.findErr != nil {
		return nil, f.findErr
	}
	if appName != "App" || environment != "prod" {
		return nil, repository.ErrNotFound
	}
	return &models.Config{ClientID: "cid"}, nil
}

type fakeClient struct {
	tokenErr    error
	userInfoErr error
	info        truecaller.UserInfo
}

func (f *fakeClient) ExchangeCode(_ context.Context, clientID, code, verifier string) (string, error) {
	if clientID != "cid" || code != "c" || verifier != "v" {
		return "", errors.New("unexpected exchange arguments")
	}
	return "tok", f.tokenErr
}

func (f *fakeClient) UserInfo(context.Context, string) (truecaller.UserInfo, error) {
	return f.info, f.userInfoErr
}

func serve(repo *fakeRepo, client *fakeClient, path, body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	h := New(service.New(repo, client, "prod"))
	router := gin.New()
	router.POST("/api/v1/truecaller-configs", h.CreateConfig)
	RegisterRoutes(router.Group("/api/v1"), h)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return w
}

// apiErr is a non-2xx answer from Truecaller.
func apiErr(op string, status int) error {
	return &truecaller.APIError{Op: op, StatusCode: status}
}

func TestVerify(t *testing.T) {
	const ok = `{"app_name":"App","authorization_code":"c","code_verifier":"v"}`
	verified := func(phone string) truecaller.UserInfo {
		return truecaller.UserInfo{PhoneNumber: phone, PhoneNumberVerified: true}
	}
	const success = `{"data":{"country_code":"91","phone":"9876543210"}}`

	tests := []struct {
		name   string
		body   string
		repo   fakeRepo
		client fakeClient
		status int
		want   string // exact body, checked when set
	}{
		{name: "verified", client: fakeClient{info: verified("919876543210")}, status: 200, want: success},
		{name: "leading plus", client: fakeClient{info: verified("+919876543210")}, status: 200, want: success},
		{name: "national part starting with 91", client: fakeClient{info: verified("919198765432")}, status: 200,
			want: `{"data":{"country_code":"91","phone":"9198765432"}}`},
		{name: "not verified", client: fakeClient{info: truecaller.UserInfo{PhoneNumber: "919876543210"}}, status: 422},
		{name: "no number", client: fakeClient{info: verified("")}, status: 422},
		{name: "without country code", client: fakeClient{info: verified("9876543210")}, status: 422},
		{name: "foreign number", client: fakeClient{info: verified("14155550123")}, status: 422},
		{name: "too long", client: fakeClient{info: verified("9198765432101")}, status: 422},
		{name: "missing field", body: `{"app_name":"App","authorization_code":"c"}`, status: 400},
		{name: "unknown app", body: `{"app_name":"Other","authorization_code":"c","code_verifier":"v"}`, status: 404},
		{name: "database error", repo: fakeRepo{findErr: errors.New("db down")}, status: 500},
		{name: "token 403", client: fakeClient{tokenErr: apiErr(truecaller.OpToken, 403)}, status: 401},
		{name: "token 400", client: fakeClient{tokenErr: apiErr(truecaller.OpToken, 400)}, status: 502},
		{name: "token 429", client: fakeClient{tokenErr: apiErr(truecaller.OpToken, 429)}, status: 429},
		{name: "token 503", client: fakeClient{tokenErr: apiErr(truecaller.OpToken, 503)}, status: 502},
		{name: "timeout", client: fakeClient{tokenErr: context.DeadlineExceeded}, status: 502},
		{name: "userinfo 401", client: fakeClient{userInfoErr: apiErr(truecaller.OpUserInfo, 401)}, status: 401},
		{name: "userinfo 404", client: fakeClient{userInfoErr: apiErr(truecaller.OpUserInfo, 404)}, status: 422},
		{name: "userinfo 422", client: fakeClient{userInfoErr: apiErr(truecaller.OpUserInfo, 422)}, status: 422},
		{name: "userinfo 500", client: fakeClient{userInfoErr: apiErr(truecaller.OpUserInfo, 500)}, status: 502},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := tt.body
			if body == "" {
				body = ok
			}
			w := serve(&tt.repo, &tt.client, "/api/v1/truecaller/verify", body)
			if w.Code != tt.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, tt.status, w.Body)
			}
			if tt.want != "" && w.Body.String() != tt.want {
				t.Errorf("body = %s, want %s", w.Body, tt.want)
			}
		})
	}
}

func TestCreateConfig(t *testing.T) {
	const body = `{"app_name":"App","environment":"prod","client_id":" cid "}`

	repo := &fakeRepo{}
	w := serve(repo, &fakeClient{}, "/api/v1/truecaller-configs", body)
	if w.Code != 201 || repo.created.ClientID != "cid" || !repo.created.IsActive {
		t.Fatalf("status = %d, created = %+v: %s", w.Code, repo.created, w.Body)
	}

	repo = &fakeRepo{}
	serve(repo, &fakeClient{}, "/api/v1/truecaller-configs", `{"app_name":"App","environment":"prod","client_id":"cid","is_active":false}`)
	if repo.created.IsActive {
		t.Error("is_active false was not kept")
	}

	tests := []struct {
		name   string
		body   string
		err    error
		status int
	}{
		{name: "missing client id", body: `{"app_name":"App","environment":"prod"}`, status: 400},
		{name: "blank client id", body: `{"app_name":"App","environment":"prod","client_id":"   "}`, status: 400},
		{name: "duplicate", body: body, err: repository.ErrDuplicate, status: 409},
		{name: "database error", body: body, err: errors.New("db down"), status: 500},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := serve(&fakeRepo{createErr: tt.err}, &fakeClient{}, "/api/v1/truecaller-configs", tt.body)
			if w.Code != tt.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, tt.status, w.Body)
			}
		})
	}
}
