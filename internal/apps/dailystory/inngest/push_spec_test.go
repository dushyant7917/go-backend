package inngest

import "testing"

// Events scheduled in Inngest before a deploy still carry these names, and the app's row in inngest_configs and its
// users are found by the app name, so none of them may change by accident.
func TestPushSpecIdentity(t *testing.T) {
	s := PushSpec
	if s.AppName != "DailyStoryApp" || s.PushTokenKey != "push_notification_token" || s.EventName != "dailystory/push_notification.scheduled" ||
		s.FunctionID != "dailystory-notification-sender" || s.ChannelID != "breaking_news" || s.DefaultLanguage != "hi" {
		t.Fatalf("PushSpec identity changed: %+v", s)
	}
	for _, lang := range []string{"hi", "gu", "pa", "mr", "bn"} {
		if m := s.Messages[lang]; m.Title == "" || m.Body == "" {
			t.Errorf("language %q has no text", lang)
		}
	}
}
