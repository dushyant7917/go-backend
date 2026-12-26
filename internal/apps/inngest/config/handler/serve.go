package handler

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"

	"go-backend/internal/apps/inngest/config"
	"go-backend/internal/common/response"

	"github.com/gin-gonic/gin"
	"github.com/inngest/inngestgo"
)

// CredentialsProvider is what Server needs from the config service.
type CredentialsProvider interface {
	GetCredentials(appName, environment string) (*config.Credentials, error)
}

// App is one Inngest-enabled app: its name in inngest_configs and how to register its functions on a client.
type App struct {
	Name     string
	Register func(client inngestgo.Client) error
}

// Server serves each app's Inngest functions. The app's client is built on the first request from its config row and
// cached, so rows created through POST /inngest-configs work without a restart and the order of deploy and row creation
// does not matter. A row changed by SQL is only picked up after a restart.
type Server struct {
	creds       CredentialsProvider
	environment string

	mu       sync.Mutex
	handlers map[string]http.Handler
}

// NewServer creates a Server. environment (GO_ENV) selects which config of an app is used.
func NewServer(creds CredentialsProvider, environment string) *Server {
	return &Server{creds: creds, environment: environment, handlers: map[string]http.Handler{}}
}

// Handler returns the Gin handler to mount at the app's route. No config answers 503 and a real failure (database,
// decryption) 500 to Sentry; neither is cached, so the next request tries again.
func (s *Server) Handler(app App) gin.HandlerFunc {
	return func(c *gin.Context) {
		h, err := s.handlerFor(app)
		if errors.Is(err, config.ErrNotFound) {
			log.Printf("inngest: no active config for app %q in environment %q", app.Name, s.environment)
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "inngest is not configured for this app"})
			return
		}
		if err != nil {
			response.Error(c, http.StatusInternalServerError, err, "failed to set up inngest")
			return
		}
		h.ServeHTTP(c.Writer, c.Request)
	}
}

func (s *Server) handlerFor(app App) (http.Handler, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if h, ok := s.handlers[app.Name]; ok {
		return h, nil
	}
	creds, err := s.creds.GetCredentials(app.Name, s.environment)
	if err != nil {
		return nil, err
	}
	client, err := config.NewClient(*creds)
	if err != nil {
		return nil, fmt.Errorf("create inngest client for %q: %w", app.Name, err)
	}
	if err := app.Register(client); err != nil {
		return nil, fmt.Errorf("register inngest functions for %q: %w", app.Name, err)
	}
	h := client.Serve()
	s.handlers[app.Name] = h
	return h, nil
}
