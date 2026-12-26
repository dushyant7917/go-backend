package inngest

import (
	"go-backend/pkg/notification"

	"github.com/inngest/inngestgo"
)

// RegisterFunctions registers the Sanskaar Inngest functions with the client.
func RegisterFunctions(client inngestgo.Client, pushClient *notification.ExpoPushClient) error {
	return PushSpec.Register(client, pushClient)
}
