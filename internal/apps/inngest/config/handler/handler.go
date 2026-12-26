package handler

import (
	"errors"
	"net/http"
	"strings"

	"go-backend/internal/apps/inngest/config/models"
	"go-backend/internal/apps/inngest/config/repository"
	"go-backend/internal/apps/inngest/config/service"
	"go-backend/internal/common/response"

	"github.com/gin-gonic/gin"
)

// Handler serves the Inngest config admin route.
type Handler struct {
	service service.Service
}

// New creates a Handler.
func New(svc service.Service) *Handler {
	return &Handler{service: svc}
}

// CreateConfig handles POST /api/v1/inngest-configs (registered before CORS in main.go).
func (h *Handler) CreateConfig(c *gin.Context) {
	var req models.CreateConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, http.StatusBadRequest, err, err.Error())
		return
	}
	// A pasted space would make every call fail, and "required" lets an all-space value through. Create never
	// overwrites, so a bad value could only be fixed in the database (the keys are encrypted there).
	// The same goes for the names the row is looked up by: "Sanskaar " would never match.
	req.AppName = strings.TrimSpace(req.AppName)
	req.Environment = strings.TrimSpace(req.Environment)
	req.AppID = strings.TrimSpace(req.AppID)
	req.EventKey = strings.TrimSpace(req.EventKey)
	req.SigningKey = strings.TrimSpace(req.SigningKey)
	if req.AppName == "" || req.Environment == "" || req.AppID == "" || req.EventKey == "" || req.SigningKey == "" {
		response.Error(c, http.StatusBadRequest, nil, "app_name, environment, app_id, event_key and signing_key must not be blank")
		return
	}

	created, err := h.service.CreateConfig(req)
	if errors.Is(err, repository.ErrDuplicate) {
		response.Error(c, http.StatusConflict, err, err.Error())
		return
	}
	if err != nil {
		response.Error(c, http.StatusInternalServerError, err, "failed to create inngest config")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": created}) // the keys are json:"-"
}
