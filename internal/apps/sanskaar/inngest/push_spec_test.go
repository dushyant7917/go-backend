package inngest

import "testing"

func TestPushSpec(t *testing.T) {
	s := PushSpec
	if s.AppName != "Sanskaar" || s.EventName != "sanskaar/push_notification.scheduled" ||
		s.FunctionID != "sanskaar-notification-sender" || s.ChannelID != "sanskaar-push" || s.DefaultLanguage != "hi" {
		t.Fatalf("PushSpec identity changed: %+v", s)
	}
	m := s.Messages["hi"]
	if m.Title != "🙏 भगवान का आशीर्वाद आपका इंतज़ार कर रहा है!" || m.Body != "कहीं आज का शुभ अवसर चूक न जाएं!" {
		t.Errorf("hindi text = %q / %q", m.Title, m.Body)
	}
	if len(s.Messages) != 1 {
		t.Errorf("Hindi is the only language, got %d", len(s.Messages))
	}
}
