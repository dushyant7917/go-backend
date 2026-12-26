package pushbatch

import (
	"encoding/json"
	"testing"
	"time"

	"go-backend/internal/apps/user/models"
	"go-backend/pkg/utils"

	"github.com/inngest/inngestgo"
)

var testSpec = Spec{
	AppName:           "TestApp",
	PushTokenKey:      "push_token",
	EventName:         "test/push.scheduled",
	FunctionID:        "test-sender",
	ChannelID:         "test-channel",
	NewUserWindowDays: 7,
	SpreadHours:       13,
	DefaultLanguage:   "hi",
	Messages: map[string]Template{
		"hi": {Title: "hi-title", Body: "hi-body"},
		"en": {Title: "en-title", Body: "en-body"},
	},
}

const tok = "ExponentPushToken[abcdefghijklmnop]"

func TestBuildMessages(t *testing.T) {
	msgs := testSpec.buildMessages(EventData{
		Tokens:    []string{"t1", "t2", "t3"},
		LangCodes: []string{"en", "xx"}, // "xx" is unknown, and the third user has no language at all
	})
	if len(msgs) != 3 {
		t.Fatalf("got %d messages", len(msgs))
	}
	wantTitles := []string{"en-title", "hi-title", "hi-title"}
	for i, m := range msgs {
		if m.Title != wantTitles[i] {
			t.Errorf("msg %d title = %q, want %q", i, m.Title, wantTitles[i])
		}
		if m.ChannelID != "test-channel" || m.To != []string{"t1", "t2", "t3"}[i] || m.Sound != "default" || m.Priority != "high" {
			t.Errorf("msg %d = %+v", i, m)
		}
		if m.Data["title"] != m.Title || m.Data["body"] != m.Body {
			t.Errorf("msg %d data = %v", i, m.Data)
		}
	}
}

func TestBuildUserMessages(t *testing.T) {
	users := []models.User{
		{Metadata: nil},
		{Metadata: utils.Metadata{"push_token": ""}},
		{Metadata: utils.Metadata{"push_token": "not-a-token"}},
		{Metadata: utils.Metadata{"push_token": tok, "language_code": "en"}},
		{Metadata: utils.Metadata{"push_token": tok, "language_code": "gu"}}, // not in this app's Messages
		{Metadata: utils.Metadata{"push_token": tok}},
	}
	got := buildUserMessages(testSpec, users, "ts")
	want := []string{"en", "hi", "hi"}
	if len(got) != len(want) {
		t.Fatalf("got %d messages, want %d", len(got), len(want))
	}
	for i, m := range got {
		if m.langCode != want[i] || m.token != tok {
			t.Errorf("msg %d = %+v, want lang %q", i, m, want[i])
		}
	}
}

func TestScheduleBatchTimes(t *testing.T) {
	now := time.Date(2026, 12, 26, 1, 30, 0, 0, time.UTC) // 7:00 AM IST
	one := scheduleBatchTimes(1, now, 13)
	if !one[0].Equal(now.Add(time.Hour)) {
		t.Errorf("a single batch fires at now+1h, got %v", one[0])
	}

	many := scheduleBatchTimes(5, now, 13)
	end := now.Add(14 * time.Hour)
	if !many[0].Equal(now.Add(time.Hour)) || !many[4].Equal(end) {
		t.Errorf("batches must span now+1h to now+14h, got %v .. %v", many[0], many[4])
	}
	for i := 1; i < len(many); i++ {
		if !many[i].After(many[i-1]) {
			t.Errorf("times must increase: %v", many)
		}
	}
}

func TestScheduleBatchTimesSpreadHours(t *testing.T) {
	now := time.Date(2026, 12, 26, 1, 30, 0, 0, time.UTC)
	got := scheduleBatchTimes(4, now, 6)
	if !got[0].Equal(now.Add(time.Hour)) || !got[3].Equal(now.Add(7*time.Hour)) {
		t.Errorf("must span now+1h to now+7h, got %v .. %v", got[0], got[3])
	}
}

func TestBuildBatchEventsGroupsBySizeAndKeepsPayloadContract(t *testing.T) {
	msgs := make([]userMessage, 12)
	for i := range msgs {
		msgs[i] = userMessage{token: tok, langCode: "hi"}
	}
	at := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	events := buildBatchEvents(testSpec, msgs, []time.Time{at, at.Add(time.Hour)})
	if len(events) != 2 {
		t.Fatalf("got %d events", len(events))
	}

	first := events[0].(Event)
	second := events[1].(Event)
	if first.Name != "test/push.scheduled" || len(first.Data.Tokens) != 10 || len(second.Data.Tokens) != 2 || second.Data.BatchIndex != 1 {
		t.Fatalf("events = %+v / %+v", first, second)
	}

	// events already scheduled in Inngest were written with these JSON names
	body, err := json.Marshal(second.Data)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"tokens", "lang_codes", "scheduled_at", "batch_index"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("payload lost the %q field: %s", k, body)
		}
	}
}

func TestRegister(t *testing.T) {
	key := "k"
	client, err := inngestgo.NewClient(inngestgo.ClientOpts{AppID: "test", EventKey: &key, SigningKey: &key})
	if err != nil {
		t.Fatal(err)
	}
	if err := testSpec.Register(client, nil); err != nil {
		t.Fatal(err)
	}
}

func TestValidate(t *testing.T) {
	if err := testSpec.Validate(); err != nil {
		t.Fatalf("a complete spec must be valid: %v", err)
	}

	noDefaultText := testSpec
	noDefaultText.DefaultLanguage = "fr" // not in Messages: users without a language would get a blank notification
	noTokenKey := testSpec
	noTokenKey.PushTokenKey = ""
	noChannel := testSpec
	noChannel.ChannelID = ""
	noWindow := testSpec
	noWindow.NewUserWindowDays = 0
	noSpread := testSpec
	noSpread.SpreadHours = 0
	blankBody := testSpec
	blankBody.Messages = map[string]Template{"hi": {Title: "t"}}

	for name, s := range map[string]Spec{"default language without text": noDefaultText, "no channel": noChannel, "no token key": noTokenKey, "blank body": blankBody, "no new user window": noWindow, "no spread hours": noSpread} {
		if s.Validate() == nil {
			t.Errorf("%s must be rejected", name)
		}
		if err := s.Register(nil, nil); err == nil {
			t.Errorf("%s: Register must refuse an invalid spec", name)
		}
	}
}
