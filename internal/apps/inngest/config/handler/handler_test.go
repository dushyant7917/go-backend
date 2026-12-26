package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-backend/internal/apps/inngest/config"
	"go-backend/internal/apps/inngest/config/models"
	"go-backend/internal/apps/inngest/config/repository"

	"github.com/gin-gonic/gin"
)

type fakeService struct {
	err     error
	created int
}

func (f *fakeService) CreateConfig(req models.CreateConfigRequest) (*models.Config, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.created++
	return &models.Config{AppName: req.AppName, Environment: req.Environment, AppID: req.AppID, EventKey: "enc-e", SigningKey: "enc-s", IsActive: true}, nil
}

func (f *fakeService) GetCredentials(string, string) (*config.Credentials, error) { return nil, nil }

func post(h *Handler, body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/inngest-configs", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.CreateConfig(c)
	return w
}

func TestCreateConfig(t *testing.T) {
	svc := &fakeService{}
	h := New(svc)
	ok := `{"app_name":"Sanskaar","environment":"prod","app_id":"sanskaar-app","event_key":"secret-e","signing_key":"secret-s"}`

	w := post(h, ok)
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.Body.String(), "enc-e") || strings.Contains(w.Body.String(), "secret-e") || strings.Contains(w.Body.String(), "enc-s") {
		t.Errorf("response leaks a key: %s", w.Body)
	}

	for name, body := range map[string]string{
		"blank key after trim": `{"app_name":"Sanskaar","environment":"prod","app_id":"a","event_key":"   ","signing_key":"s"}`,
		"blank app name":       `{"app_name":" ","environment":"prod","app_id":"a","event_key":"e","signing_key":"s"}`,
		"missing field":        `{"app_name":"Sanskaar","environment":"prod","app_id":"a","event_key":"e"}`,
	} {
		if w := post(h, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d", name, w.Code)
		}
	}
	if svc.created != 1 {
		t.Errorf("only the valid request should reach the service, created=%d", svc.created)
	}

	svc.err = repository.ErrDuplicate
	if w := post(h, ok); w.Code != http.StatusConflict {
		t.Errorf("duplicate: want 409, got %d", w.Code)
	}
}
