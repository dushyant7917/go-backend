package handler

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"go-backend/internal/apps/truecaller/models"
	"go-backend/internal/apps/truecaller/repository"
	"go-backend/internal/apps/truecaller/service"
	"go-backend/internal/common/response"

	"github.com/gin-gonic/gin"
)

// Handler serves the Truecaller routes.
type Handler struct {
	service service.Service
}

// New creates a Handler.
func New(svc service.Service) *Handler {
	return &Handler{service: svc}
}

// CreateConfig handles POST /api/v1/truecaller-configs (registered before CORS in main.go).
func (h *Handler) CreateConfig(c *gin.Context) {
	var req models.CreateConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, http.StatusBadRequest, err, err.Error())
		return
	}
	// A pasted space would fail every login, and "required" lets an all-space value through. Create never overwrites, so
	// a bad value could only be fixed in the database.
	req.ClientID = strings.TrimSpace(req.ClientID)
	if req.ClientID == "" {
		response.Error(c, http.StatusBadRequest, nil, "client_id must not be blank")
		return
	}

	config, err := h.service.CreateConfig(req)
	if errors.Is(err, repository.ErrDuplicate) {
		response.Error(c, http.StatusConflict, err, err.Error())
		return
	}
	if err != nil {
		response.Error(c, http.StatusInternalServerError, err, "failed to create truecaller config")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": config})
}

// Verify handles POST /api/v1/truecaller/verify. On any error the app falls back to phone OTP.
func (h *Handler) Verify(c *gin.Context) {
	var req models.VerifyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, http.StatusBadRequest, err, err.Error())
		return
	}

	result, err := h.service.Verify(c.Request.Context(), req)
	if err != nil {
		respondVerifyError(c, req.AppName, err)
		return
	}
	response.Success(c, result)
}

// respondVerifyError sends the status for a Verify error. Every failure is logged, which is how a setup problem (wrong
// client id, missing scope, no config) shows up. A caller that hung up is answered 499 and not reported. Only 5xx also
// go to Sentry, through response.Error: anyone can cause a 4xx with a junk code.
func respondVerifyError(c *gin.Context, appName string, err error) {
	if response.ClientGone(c, fmt.Sprintf("truecaller verify app %q", appName), err) { // the app hung up: not an outage, nothing to report
		return
	}
	status, message := http.StatusInternalServerError, "failed to verify with truecaller"
	switch {
	case errors.Is(err, service.ErrNotConfigured):
		status, message = http.StatusNotFound, service.ErrNotConfigured.Error()
	case errors.Is(err, service.ErrRejected):
		status, message = http.StatusUnauthorized, service.ErrRejected.Error()
	case errors.Is(err, service.ErrUnusableNumber):
		status, message = http.StatusUnprocessableEntity, service.ErrUnusableNumber.Error()
	case errors.Is(err, service.ErrRateLimited):
		status, message = http.StatusTooManyRequests, service.ErrRateLimited.Error()
	case errors.Is(err, service.ErrUnavailable):
		status, message = http.StatusBadGateway, service.ErrUnavailable.Error()
	}

	err = fmt.Errorf("app %q: %w", appName, err) // quoted: the name is the caller's input
	log.Printf("truecaller verify: status %d: %v", status, err)
	response.Error(c, status, err, message)
}
