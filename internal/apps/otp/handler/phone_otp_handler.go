package handler

import (
	"errors"
	"net/http"

	"go-backend/internal/apps/otp/models"
	"go-backend/internal/apps/otp/service"
	commonResponse "go-backend/internal/common/response"

	"github.com/gin-gonic/gin"
)

const genericOTPError = "Something went wrong. Please try again."

// PhoneOTPHandler handles HTTP endpoints for Phone OTP
type PhoneOTPHandler struct {
	service service.PhoneOTPService
}

// NewPhoneOTPHandler creates a new instance of PhoneOTPHandler
func NewPhoneOTPHandler(service service.PhoneOTPService) *PhoneOTPHandler {
	return &PhoneOTPHandler{service: service}
}

// CreateOrUpdateOTP handles POST /api/v1/otp/phone
func (h *PhoneOTPHandler) CreateOrUpdateOTP(c *gin.Context) {
	var req models.CreatePhoneOTPRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	otp, err := h.service.CreateOrUpdateOTP(req)
	if err != nil {
		// The apps show this message to the user as it is, so it never carries the provider's text; that stays in the
		// error sent to Sentry.
		switch {
		case errors.Is(err, service.ErrInvalidPhone):
			c.JSON(http.StatusBadRequest, gin.H{"error": "Please enter a valid phone number"})
		case errors.Is(err, service.ErrProviderUnavailable):
			commonResponse.Error(c, http.StatusServiceUnavailable, err, "We couldn't send the OTP right now. Please try again in a minute.")
		default:
			commonResponse.Error(c, http.StatusInternalServerError, err, genericOTPError)
		}
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": otp})
}

// VerifyOTP handles POST /api/v1/otp/phone/verify
func (h *PhoneOTPHandler) VerifyOTP(c *gin.Context) {
	var req models.VerifyPhoneOTPRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	resp, err := h.service.VerifyOTP(req)
	if err != nil {
		if err.Error() == "otp not found" {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		commonResponse.Error(c, http.StatusInternalServerError, err, genericOTPError)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": resp})
}
