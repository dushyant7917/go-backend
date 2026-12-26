package inngest

import (
	"go-backend/internal/common/constants"
	"go-backend/internal/common/pushbatch"
)

// PushSpec is Sanskaar's daily push to new users (the flow itself is in pushbatch). Hindi is the only language, so every
// user gets it; another language is one more Messages entry.
var PushSpec = pushbatch.Spec{
	AppName:           constants.AppNameSanskaar,
	PushTokenKey:      "expo_push_notification_token",
	EventName:         "sanskaar/push_notification.scheduled",
	FunctionID:        "sanskaar-notification-sender",
	ChannelID:         "sanskaar-push",
	NewUserWindowDays: 3,
	SpreadHours:       6, // now+1h to now+7h
	DefaultLanguage:   "hi",
	Messages: map[string]pushbatch.Template{
		"hi": {
			Title: "🙏 भगवान का आशीर्वाद आपका इंतज़ार कर रहा है!",
			Body:  "कहीं आज का शुभ अवसर चूक न जाएं!",
		},
	},
}
