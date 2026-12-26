package inngest

import (
	"go-backend/internal/common/constants"
	"go-backend/internal/common/pushbatch"
)

// PushSpec is DailyStory's daily push to new users (the flow itself is in pushbatch). The event name and function id must
// not change: events scheduled before a deploy still carry them.
var PushSpec = pushbatch.Spec{
	AppName:           constants.AppNameDailyStory,
	PushTokenKey:      "push_notification_token",
	EventName:         "dailystory/push_notification.scheduled",
	FunctionID:        "dailystory-notification-sender",
	ChannelID:         "breaking_news",
	NewUserWindowDays: 7,
	SpreadHours:       13, // the cron runs about 7:00 AM IST, so now+1h to now+14h is 8:00 AM to 9:00 PM IST
	DefaultLanguage:   "hi",
	Messages: map[string]pushbatch.Template{
		"hi": {
			Title: "आपके लिए नए न्यूज़ पोस्टर्स तैयार हैं!",
			Body:  "नए पोस्टर्स शेयर करें और लोगों के बीच वायरल हो जाएं।",
		},
		"gu": {
			Title: "તમારા માટે નવા ન્યૂઝ પોસ્ટર્સ તૈયાર છે!",
			Body:  "નવા પોસ્ટર્સ શેર કરો અને લોકોમાં વાયરલ થઈ જાઓ.",
		},
		"pa": {
			Title: "ਤੁਹਾਡੇ ਲਈ ਨਵੇਂ ਨਿਊਜ਼ ਪੋਸਟਰ ਤਿਆਰ ਹਨ!",
			Body:  "ਨਵੇਂ ਪੋਸਟਰ ਸ਼ੇਅਰ ਕਰੋ ਅਤੇ ਲੋਕਾਂ ਵਿੱਚ ਵਾਇਰਲ ਹੋ ਜਾਓ।",
		},
		"mr": {
			Title: "तुमच्यासाठी नवीन न्यूज पोस्टर्स तयार आहेत!",
			Body:  "नवीन पोस्टर्स शेअर करा आणि लोकांमध्ये व्हायरल व्हा.",
		},
		"bn": {
			Title: "আপনার জন্য নতুন নিউজ পোস্টার তৈরি!",
			Body:  "নতুন পোস্টার শেয়ার করুন এবং মানুষের মধ্যে ভাইরাল হয়ে যান।",
		},
	},
}
