// Package pushbatch is the daily "push to new users" flow every app shares: a cron finds the eligible users and sends one
// Inngest event per batch of tokens, and a function on the server sleeps until the event's time and sends the batch
// through Expo. An app only declares what differs, in a Spec; its event name and function id must never change, because
// events scheduled before a deploy still carry them.
package pushbatch

import (
	"context"
	"fmt"
	"log"
	"time"

	"go-backend/pkg/notification"

	"github.com/inngest/inngestgo"
	"github.com/inngest/inngestgo/step"
)

// Template is one language's notification text.
type Template struct {
	Title string
	Body  string
}

// Spec is everything that differs between apps.
type Spec struct {
	AppName           string              // users.app_name, and the app's row in inngest_configs
	PushTokenKey      string              // users.metadata key the app saves the user's Expo push token under
	EventName         string              // the Inngest event of one batch
	FunctionID        string              // the Inngest function that sends it
	ChannelID         string              // Android notification channel the app created
	NewUserWindowDays int                 // only users created within this many days are pushed
	SpreadHours       int                 // length of the delivery window, which starts at now+1h (13 = now+1h to now+14h)
	DefaultLanguage   string              // used for a user without a language, or one with no entry in Messages
	Messages          map[string]Template // text by language code
}

// EventData is the payload of one batch event. Tokens and LangCodes are parallel (index i = same user). The JSON names
// are part of the contract with events already scheduled in Inngest.
type EventData struct {
	Tokens      []string  `json:"tokens"`
	LangCodes   []string  `json:"lang_codes"`
	ScheduledAt time.Time `json:"scheduled_at"`
	BatchIndex  int       `json:"batch_index"`
}

// Event is the typed Inngest event of one batch.
type Event = inngestgo.GenericEvent[EventData]

// Validate catches a Spec that would send blank notifications or fail at the first send: every field is required and the
// default language must have a text.
func (s Spec) Validate() error {
	if s.AppName == "" || s.PushTokenKey == "" || s.EventName == "" || s.FunctionID == "" || s.ChannelID == "" || s.DefaultLanguage == "" {
		return fmt.Errorf("push spec %+v: app name, push token key, event name, function id, channel id and default language are required", s)
	}
	if s.NewUserWindowDays <= 0 || s.SpreadHours <= 0 {
		return fmt.Errorf("push spec %q: new user window days and spread hours must be positive", s.AppName)
	}
	if t, ok := s.Messages[s.DefaultLanguage]; !ok || t.Title == "" || t.Body == "" {
		return fmt.Errorf("push spec %q: the default language %q needs a title and a body", s.AppName, s.DefaultLanguage)
	}
	return nil
}

// Register adds the app's batch sender function to the Inngest client.
func (s Spec) Register(client inngestgo.Client, pushClient *notification.ExpoPushClient) error {
	if err := s.Validate(); err != nil {
		return err
	}
	_, err := inngestgo.CreateFunction(
		client,
		inngestgo.FunctionOpts{ID: s.FunctionID},
		inngestgo.EventTrigger(s.EventName, nil),
		s.senderFunc(pushClient),
	)
	return err
}

// senderFunc is the function body: sleep until the batch's time, then send it.
func (s Spec) senderFunc(pushClient *notification.ExpoPushClient) inngestgo.SDKFunction[EventData] {
	return func(ctx context.Context, input inngestgo.Input[EventData]) (any, error) {
		data := input.Event.Data

		step.SleepUntil(ctx, "wait-until-send-time", data.ScheduledAt)

		result, err := step.Run(ctx, "send-batch", func(ctx context.Context) (map[string]int64, error) {
			return s.sendBatch(pushClient, data)
		})
		if err != nil {
			return nil, err
		}

		log.Printf("[inngest] %s batch %d sent: success=%d failed=%d\n",
			s.AppName, data.BatchIndex, result["success"], result["failed"])
		return result, nil
	}
}

// sendBatch sends one batch through Expo and counts the outcomes.
func (s Spec) sendBatch(pushClient *notification.ExpoPushClient, data EventData) (map[string]int64, error) {
	results, err := pushClient.SendBatch(s.buildMessages(data))
	if err != nil {
		return nil, fmt.Errorf("SendBatch failed for %s batch %d: %w", s.AppName, data.BatchIndex, err)
	}

	var success, failed int64
	for _, r := range results {
		if r != nil {
			failed++
		} else {
			success++
		}
	}
	return map[string]int64{"success": success, "failed": failed}, nil
}

// buildMessages turns the event's parallel token / language slices into Expo messages. A missing or unknown language
// gets the default one.
func (s Spec) buildMessages(data EventData) []notification.ExpoMessage {
	messages := make([]notification.ExpoMessage, 0, len(data.Tokens))
	for i, token := range data.Tokens {
		langCode := s.DefaultLanguage
		if i < len(data.LangCodes) {
			langCode = data.LangCodes[i]
		}
		tmpl, ok := s.Messages[langCode]
		if !ok {
			tmpl = s.Messages[s.DefaultLanguage]
		}
		messages = append(messages, notification.ExpoMessage{
			To:        token,
			Title:     tmpl.Title,
			Body:      tmpl.Body,
			Data:      map[string]interface{}{"title": tmpl.Title, "body": tmpl.Body},
			Sound:     "default",
			Priority:  "high",
			ChannelID: s.ChannelID,
		})
	}
	return messages
}
