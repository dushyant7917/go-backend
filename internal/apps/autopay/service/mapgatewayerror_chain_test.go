package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"go-backend/internal/apps/autopay/gateway"
)

// The handler tells "the caller hung up" from "the gateway is down" with errors.Is(err, context.Canceled), so the
// cancellation must survive mapGatewayError (both for a bare cancel from Call and a transient transport error).
func TestMapGatewayErrorKeepsCancellation(t *testing.T) {
	transport := gateway.NewError(gateway.ErrorKindTransient, "transport", "",
		fmt.Errorf(`Post "https://api.cashfree.com/pg/subscriptions": %w`, context.Canceled))
	for name, in := range map[string]error{"bare cancel": context.Canceled, "transport error": transport} {
		err := mapGatewayError("create mandate", in)
		if !errors.Is(err, ErrGatewayUnavailable) {
			t.Errorf("%s: lost ErrGatewayUnavailable: %v", name, err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s: lost the cancellation, so the handler cannot tell a client abort from an outage: %v", name, err)
		}
	}
}
