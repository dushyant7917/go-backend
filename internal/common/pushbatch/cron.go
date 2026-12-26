package pushbatch

import (
	"context"
	"log"
	"time"

	inngestconfig "go-backend/internal/apps/inngest/config/service"
	"go-backend/internal/apps/user/models"
	"go-backend/internal/apps/user/repository"
	"go-backend/internal/common/database"
	"go-backend/pkg/notification"
	"go-backend/pkg/utils"

	"github.com/joho/godotenv"
)

const (
	batchSize = 10

	// Eligibility window (in days)
	newUserWindowDays = 7 // users created within this window with no active recurring payment

	// Notification delivery window: now+1h – 9pm IST (3:30pm UTC)
	windowEndHourUTC   = 15
	windowEndMinuteUTC = 30
)

// ist is for showing times in logs; scheduling itself stays in UTC
var ist = time.FixedZone("IST", 19800)

// userMessage pairs a push token with its localized notification message
type userMessage struct {
	token    string
	langCode string
}

// RunCron is the whole cron of an app: find the eligible new users, split them into batches, and send one Inngest event
// per batch, spread over now+1h to 9pm IST. It returns when there is nothing to send and exits the process on errors.
func RunCron(spec Spec) {
	if err := spec.Validate(); err != nil {
		log.Fatalf("✗ %v\n", err)
	}

	env := utils.GetEnv("GO_ENV", "local")
	envFile := ".env." + env
	if err := godotenv.Load(envFile); err != nil {
		if err := godotenv.Load(); err != nil {
			log.Printf("No %s or .env file found, using environment variables", envFile)
		}
	}

	timestamp := time.Now().Format("2006-01-02 15:04:05")
	log.Printf("[%s] Starting push notification scheduler for app: %s\n", timestamp, spec.AppName)

	db, err := database.NewCronConnection(database.ConfigFromEnv())
	if err != nil {
		log.Fatalf("[%s] ✗ Failed to connect to database: %v\n", timestamp, err)
	}
	log.Printf("[%s] Database connected\n", timestamp)

	users, err := repository.NewUserRepository(db).FindUsersEligibleForPushNotification(spec.AppName, spec.PushTokenKey, newUserWindowDays)
	if err != nil {
		log.Fatalf("[%s] ✗ Failed to find eligible users: %v\n", timestamp, err)
	}
	if len(users) == 0 {
		log.Printf("[%s] No eligible users found\n", timestamp)
		return
	}
	log.Printf("[%s] Found %d eligible users\n", timestamp, len(users))

	msgs := buildUserMessages(spec, users, timestamp)
	if len(msgs) == 0 {
		log.Printf("[%s] No valid push notification tokens found\n", timestamp)
		return
	}
	log.Printf("[%s] Scheduling notifications for %d users in batches of %d\n", timestamp, len(msgs), batchSize)

	numBatches := (len(msgs) + batchSize - 1) / batchSize
	batchTimes := scheduleBatchTimes(numBatches, time.Now())
	log.Printf("[%s] %d batches scheduled from %s to %s (IST)\n",
		timestamp, numBatches,
		batchTimes[0].In(ist).Format("15:04"),
		batchTimes[len(batchTimes)-1].In(ist).Format("15:04"),
	)

	events := buildBatchEvents(spec, msgs, batchTimes)

	inngestClient, err := inngestconfig.NewClientForApp(db, spec.AppName, env)
	if err != nil {
		log.Fatalf("[%s] ✗ Failed to create Inngest client: %v\n", timestamp, err)
	}

	ids, err := inngestClient.SendMany(context.Background(), events)
	if err != nil {
		log.Fatalf("[%s] ✗ Failed to send Inngest events: %v\n", timestamp, err)
	}

	log.Printf("[%s] ✓ Scheduled %d batch events via Inngest\n", timestamp, len(ids))
	for i, id := range ids {
		log.Printf("[%s]   batch %d → event id %s (scheduled at %s IST)\n",
			timestamp, i, id, batchTimes[i].In(ist).Format("15:04"))
	}
}

// buildUserMessages constructs token+langCode pairs for users with valid push tokens.
func buildUserMessages(spec Spec, users []models.User, timestamp string) []userMessage {
	msgs := make([]userMessage, 0, len(users))

	for _, user := range users {
		if user.Metadata == nil {
			continue
		}

		token, ok := user.Metadata[spec.PushTokenKey].(string)
		if !ok || token == "" {
			continue
		}

		if !notification.ValidatePushToken(token) {
			log.Printf("[%s] Skipping invalid token for user %s\n", timestamp, user.ID)
			continue
		}

		langCode := spec.DefaultLanguage
		if lc, ok := user.Metadata["language_code"].(string); ok && lc != "" {
			if _, supported := spec.Messages[lc]; supported {
				langCode = lc
			}
		}

		msgs = append(msgs, userMessage{token: token, langCode: langCode})
	}

	return msgs
}

// scheduleBatchTimes returns M evenly-spaced times within the now+1h – 9pm IST window.
// If M == 1 the single batch fires at windowStart (now+1h).
func scheduleBatchTimes(m int, today time.Time) []time.Time {
	d := today.UTC()
	windowStart := today.UTC().Add(time.Hour).Truncate(time.Minute)
	windowEnd := time.Date(d.Year(), d.Month(), d.Day(), windowEndHourUTC, windowEndMinuteUTC, 0, 0, time.UTC)

	times := make([]time.Time, m)
	if m == 1 {
		times[0] = windowStart
		return times
	}
	interval := windowEnd.Sub(windowStart) / time.Duration(m-1)
	for i := range times {
		times[i] = windowStart.Add(time.Duration(i) * interval)
	}
	return times
}

// buildBatchEvents divides userMessages into groups of batchSize and returns
// one Inngest event per group with its scheduled delivery time.
func buildBatchEvents(spec Spec, msgs []userMessage, batchTimes []time.Time) []any {
	events := make([]any, 0, len(batchTimes))
	for i, t := range batchTimes {
		start := i * batchSize
		end := min(start+batchSize, len(msgs))
		group := msgs[start:end]

		tokens := make([]string, len(group))
		langCodes := make([]string, len(group))
		for j, m := range group {
			tokens[j] = m.token
			langCodes[j] = m.langCode
		}

		events = append(events, Event{
			Name: spec.EventName,
			Data: EventData{
				Tokens:      tokens,
				LangCodes:   langCodes,
				ScheduledAt: t,
				BatchIndex:  i,
			},
		})
	}
	return events
}
