package handler

import (
	"go-backend/internal/common/middleware"

	sentrygin "github.com/getsentry/sentry-go/gin"
	"github.com/gin-gonic/gin"
)

// verifyRateLimitPerMin is the total requests/min allowed on the verify route (per server instance), as for OTP.
const verifyRateLimitPerMin = 100

// RegisterRoutes registers the Truecaller routes. The config POST is registered in main.go before CORS.
func RegisterRoutes(v1 *gin.RouterGroup, h *Handler) {
	g := v1.Group("/truecaller")
	g.Use(middleware.GlobalRateLimit("truecaller", verifyRateLimitPerMin))
	{
		g.POST("/verify", dropBodyFromSentry, h.Verify)
	}
}

// dropBodyFromSentry keeps the authorization code and verifier out of Sentry: its middleware attaches the request body to
// every event of a request.
func dropBodyFromSentry(c *gin.Context) {
	if hub := sentrygin.GetHubFromContext(c); hub != nil {
		hub.Scope().SetRequestBody(nil)
	}
}
