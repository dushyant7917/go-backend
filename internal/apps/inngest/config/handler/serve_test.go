package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go-backend/internal/apps/inngest/config"

	"github.com/gin-gonic/gin"
	"github.com/inngest/inngestgo"
)

type fakeProvider struct {
	rows map[string]*config.Credentials
	err  error
	asks int
}

func (f *fakeProvider) GetCredentials(app, env string) (*config.Credentials, error) {
	f.asks++
	if f.err != nil {
		return nil, f.err
	}
	c, ok := f.rows[app+"/"+env]
	if !ok {
		return nil, config.ErrNotFound
	}
	return c, nil
}

func get(h gin.HandlerFunc) int {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/inngest/x", nil)
	h(c)
	return w.Code
}

func countingApp(name string, registered *int) App {
	return App{Name: name, Register: func(inngestgo.Client) error { *registered++; return nil }}
}

func TestNoConfigIs503ThenWorksWithoutRestart(t *testing.T) {
	p := &fakeProvider{rows: map[string]*config.Credentials{}}
	var registered int
	h := NewServer(p, "prod").Handler(countingApp("Sanskaar", &registered))

	if code := get(h); code != http.StatusServiceUnavailable {
		t.Fatalf("no row: want 503, got %d", code)
	}
	if registered != 0 {
		t.Fatal("nothing should be registered without a config")
	}

	// the row is created later through the API
	p.rows["Sanskaar/prod"] = &config.Credentials{AppID: "sanskaar-app", EventKey: "e", SigningKey: "s"}
	if code := get(h); code == http.StatusServiceUnavailable || code >= 500 {
		t.Fatalf("after the row exists: got %d", code)
	}
	if registered != 1 {
		t.Fatalf("functions registered %d times, want 1", registered)
	}

	// built once and cached
	get(h)
	get(h)
	if registered != 1 || p.asks != 2 {
		t.Errorf("client must be cached: registered=%d, config reads=%d (want 1 and 2)", registered, p.asks)
	}
}

func TestFailureIs500AndNotCached(t *testing.T) {
	p := &fakeProvider{err: errors.New("decrypt failed")}
	var registered int
	h := NewServer(p, "prod").Handler(countingApp("DailyStoryApp", &registered))

	if code := get(h); code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", code)
	}

	p.err = nil
	p.rows = map[string]*config.Credentials{"DailyStoryApp/prod": {AppID: "go-backend", EventKey: "e", SigningKey: "s"}}
	if code := get(h); code >= 500 {
		t.Fatalf("a failure must not be cached, got %d", code)
	}
}

func TestAppsGetTheirOwnClient(t *testing.T) {
	p := &fakeProvider{rows: map[string]*config.Credentials{
		"DailyStoryApp/prod": {AppID: "go-backend", EventKey: "e1", SigningKey: "s1"},
		"Sanskaar/prod":      {AppID: "sanskaar-app", EventKey: "e2", SigningKey: "s2"},
	}}
	var daily, sanskaar int
	srv := NewServer(p, "prod")
	hd := srv.Handler(countingApp("DailyStoryApp", &daily))
	hs := srv.Handler(countingApp("Sanskaar", &sanskaar))

	get(hd)
	get(hs)
	get(hd)
	if daily != 1 || sanskaar != 1 {
		t.Fatalf("each app registers on its own client once: daily=%d sanskaar=%d", daily, sanskaar)
	}
}

func TestEnvironmentSelectsTheRow(t *testing.T) {
	p := &fakeProvider{rows: map[string]*config.Credentials{"Sanskaar/prod": {AppID: "a", EventKey: "e", SigningKey: "s"}}}
	var n int
	if code := get(NewServer(p, "local").Handler(countingApp("Sanskaar", &n))); code != http.StatusServiceUnavailable {
		t.Fatalf("a prod row must not serve local: got %d", code)
	}
}
