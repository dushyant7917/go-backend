package response

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestClientGone(t *testing.T) {
	canceled := fmt.Errorf("verify: %w", context.Canceled)
	tests := []struct {
		name      string
		err       error
		ctxDone   bool
		wantGone  bool
		wantState int
	}{
		{name: "canceled and the request is done", err: canceled, ctxDone: true, wantGone: true, wantState: StatusClientClosedRequest},
		{name: "canceled but the request is alive (internal cancel)", err: canceled, ctxDone: false},
		{name: "upstream failure while the client left", err: errors.New("status 503"), ctxDone: true},
		{name: "upstream timeout while the client left", err: context.DeadlineExceeded, ctxDone: true},
		{name: "no error", err: nil, ctxDone: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			ctx, cancel := context.WithCancel(context.Background())
			if tt.ctxDone {
				cancel()
			}
			defer cancel()

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/x", nil).WithContext(ctx)

			if got := ClientGone(c, "op", tt.err); got != tt.wantGone {
				t.Fatalf("ClientGone = %v, want %v", got, tt.wantGone)
			}
			if tt.wantGone && w.Code != tt.wantState {
				t.Errorf("status = %d, want %d", w.Code, tt.wantState)
			}
			if !tt.wantGone && w.Body.Len() != 0 {
				t.Errorf("wrote a response although the error is not a client abort: %s", w.Body.String())
			}
		})
	}
}
