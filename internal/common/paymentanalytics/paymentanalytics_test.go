package paymentanalytics

import (
	"errors"
	"reflect"
	"testing"

	metaEventModels "go-backend/internal/apps/meta_event/models"
	metaEventSvc "go-backend/internal/apps/meta_event/service"
	metaDatasetModels "go-backend/internal/apps/metadataset/config/models"
	metaDatasetRepository "go-backend/internal/apps/metadataset/config/repository"
	posthogModels "go-backend/internal/apps/posthog/config/models"
	posthogRepository "go-backend/internal/apps/posthog/config/repository"
	userModels "go-backend/internal/apps/user/models"
	"go-backend/internal/common/constants"
	"go-backend/pkg/notification"
	"go-backend/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ---- helpers

func TestStateAndLanguageCode(t *testing.T) {
	user := &userModels.User{Metadata: map[string]interface{}{"state_id": "mh", "language_code": "hi"}}
	if s, l := stateAndLanguageCode(user, constants.AppNameDailyStory); s == nil || *s != "mh" || l == nil || *l != "hi" {
		t.Fatalf("got (%v, %v)", s, l)
	}
	if s, l := stateAndLanguageCode(user, "some-other-app"); s != nil || l != nil {
		t.Fatal("only DailyStory carries state and language")
	}
	if s, l := stateAndLanguageCode(nil, constants.AppNameDailyStory); s != nil || l != nil {
		t.Fatal("a nil user has none")
	}
	empty := &userModels.User{Metadata: map[string]interface{}{"state_id": "", "language_code": 7}}
	if s, l := stateAndLanguageCode(empty, constants.AppNameDailyStory); s != nil || l != nil {
		t.Fatal("empty or non-string values are ignored")
	}
}

func TestUserSignals(t *testing.T) {
	cc, ph := "91", "9876543210"
	if phone, _, _ := userSignals(&userModels.User{CountryCode: &cc, Phone: &ph}); phone != "+919876543210" {
		t.Fatalf("phone = %q", phone)
	}
	plusCC := "+91"
	if phone, _, _ := userSignals(&userModels.User{CountryCode: &plusCC, Phone: &ph}); phone != "+919876543210" {
		t.Fatalf("phone with a + country code = %q", phone)
	}
	if phone, _, _ := userSignals(&userModels.User{Phone: &ph}); phone != "" {
		t.Fatalf("a missing country code gives no phone, got %q", phone)
	}
	trunk := "09876543210"
	if phone, _, _ := userSignals(&userModels.User{CountryCode: &cc, Phone: &trunk}); phone != "+919876543210" {
		t.Fatalf("a leading 0 of the national number is dropped, got %q", phone)
	}
	phone, appData, ids := userSignals(nil)
	if phone != "" || ids != (notification.DeviceIDs{}) || !reflect.DeepEqual(appData, notification.DefaultAppData()) {
		t.Fatalf("a nil user has no phone and Meta's fallback app data, got (%q, %+v)", phone, appData)
	}
}

// ---- fakes

type fakeMetaEvents struct {
	metaEventSvc.MetaEventService
	err   error
	calls int
}

func (f *fakeMetaEvents) CreateMetaEvent(_ *gorm.DB, userID uuid.UUID, appName, name string, _ utils.Metadata) (*metaEventModels.MetaEvent, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &metaEventModels.MetaEvent{ID: uuid.New(), UserID: userID, AppName: appName, Name: name}, nil
}

type fakeMetaConfigs struct {
	metaDatasetRepository.MetaDatasetConfigRepository
	cfg *metaDatasetModels.MetaDatasetConfig
	err error
}

func (f fakeMetaConfigs) FindByAppNameAndEnv(string, string) (*metaDatasetModels.MetaDatasetConfig, error) {
	return f.cfg, f.err
}

type fakeMetaSender struct {
	sent []notification.MetaEventData
	err  error
}

func (f *fakeMetaSender) SendEvent(e notification.MetaEventData) error {
	f.sent = append(f.sent, e)
	return f.err
}

type fakePostHogConfigs struct {
	posthogRepository.PostHogConfigRepository
	cfg *posthogModels.PostHogConfig
	err error
}

func (f fakePostHogConfigs) FindByAppNameAndEnv(string, string) (*posthogModels.PostHogConfig, error) {
	return f.cfg, f.err
}

type sentPostHog struct {
	host, key, event, distinctID string
	props                        map[string]interface{}
}

type fakePostHogSender struct {
	sent []sentPostHog
	err  error
}

func (f *fakePostHogSender) SendEvent(host, key, event, distinctID string, props map[string]interface{}) error {
	f.sent = append(f.sent, sentPostHog{host, key, event, distinctID, props})
	return f.err
}

// ---- Meta

func metaFixture() (*MetaPublisher, *fakeMetaEvents, *fakeMetaSender, MetaEvent) {
	events, sender := &fakeMetaEvents{}, &fakeMetaSender{}
	p := &MetaPublisher{
		Events:  events,
		Configs: fakeMetaConfigs{cfg: &metaDatasetModels.MetaDatasetConfig{DatasetID: "ds-1", AccessToken: "tok", IsActive: true}},
		Client:  sender,
	}
	ev := MetaEvent{UserID: uuid.New(), AppName: "app", Currency: "INR", AmountPaise: 79900, Name: "Purchase", ContentName: "app Recurring Payment - Cycle 2", EntityTag: "recurring_payment_id", EntityID: "rp-1"}
	return p, events, sender, ev
}

func TestMetaPublishRecordsTheEventAndSendsIt(t *testing.T) {
	p, events, sender, ev := metaFixture()
	cc, ph := "91", "9876543210"
	p.Publish(ev, &userModels.User{CountryCode: &cc, Phone: &ph})
	if events.calls != 1 || len(sender.sent) != 1 {
		t.Fatalf("recorded %d, sent %d", events.calls, len(sender.sent))
	}
	got := sender.sent[0]
	if got.DatasetID != "ds-1" || got.AccessToken != "tok" || got.EventName != "Purchase" || got.ActionSource != "app" || got.EventID == "" {
		t.Fatalf("sent %+v", got)
	}
	if got.CustomData.Value != 799.0 || got.CustomData.Currency != "INR" || got.CustomData.ContentName != ev.ContentName {
		t.Fatalf("custom data %+v", got.CustomData)
	}
	if got.UserData.Phone != notification.HashPhone("919876543210") || got.UserData.ExternalID != ev.UserID.String() {
		t.Fatalf("user data %+v", got.UserData)
	}
}

func TestMetaPublishSendsTheDeviceIDs(t *testing.T) {
	p, _, sender, ev := metaFixture()
	p.Publish(ev, &userModels.User{Metadata: map[string]interface{}{"app_data": map[string]interface{}{"madid": "ad-1", "anon_id": "XZ1"}}})
	if len(sender.sent) != 1 || sender.sent[0].UserData.MadID != "ad-1" || sender.sent[0].UserData.AnonID != "XZ1" {
		t.Fatalf("sent %+v", sender.sent)
	}
}

func TestMetaPublishLooksTheUserUpOnlyWhenGivenNone(t *testing.T) {
	p, _, _, ev := metaFixture()
	lookups := 0
	p.FindUser = func(uuid.UUID) (*userModels.User, error) { lookups++; return &userModels.User{}, nil }
	p.Publish(ev, nil)
	p.Publish(ev, &userModels.User{})
	if lookups != 1 {
		t.Fatalf("%d lookups, want 1 (only for the event without a user)", lookups)
	}
}

func TestMetaPublishCarriesOnWhenTheUserCannotBeFound(t *testing.T) {
	p, _, sender, ev := metaFixture()
	p.FindUser = func(uuid.UUID) (*userModels.User, error) { return nil, errors.New("gone") }
	p.Publish(ev, nil)
	if len(sender.sent) != 1 {
		t.Fatal("the event must still be sent, with the fallback app data")
	}
}

func TestMetaPublishStopsEarlyAndNeverPanics(t *testing.T) {
	t.Run("the meta_events row cannot be created: no config lookup, no send", func(t *testing.T) {
		p, events, sender, ev := metaFixture()
		events.err = errors.New("db down")
		p.Publish(ev, nil)
		if len(sender.sent) != 0 {
			t.Fatal("sent without a row")
		}
	})
	t.Run("no config", func(t *testing.T) {
		p, _, sender, ev := metaFixture()
		p.Configs = fakeMetaConfigs{err: gorm.ErrRecordNotFound}
		p.Publish(ev, nil)
		if len(sender.sent) != 0 {
			t.Fatal("sent without a config")
		}
	})
	t.Run("inactive config, or no dataset id", func(t *testing.T) {
		for _, cfg := range []*metaDatasetModels.MetaDatasetConfig{{DatasetID: "ds", AccessToken: "t"}, {IsActive: true, AccessToken: "t"}} {
			p, _, sender, ev := metaFixture()
			p.Configs = fakeMetaConfigs{cfg: cfg}
			p.Publish(ev, nil)
			if len(sender.sent) != 0 {
				t.Fatalf("sent with config %+v", cfg)
			}
		}
	})
	t.Run("the send fails: reported, not returned", func(t *testing.T) {
		p, _, sender, ev := metaFixture()
		sender.err = errors.New("meta 500")
		p.Publish(ev, nil) // must not panic
		if len(sender.sent) != 1 {
			t.Fatal("the send was not attempted")
		}
	})
}

// ---- PostHog

func postHogFixture() (*PostHogPublisher, *fakePostHogSender, PostHogEvent) {
	sender := &fakePostHogSender{}
	p := &PostHogPublisher{
		Configs: fakePostHogConfigs{cfg: &posthogModels.PostHogConfig{Host: "https://ph.example", APIKey: "key", IsActive: true}},
		Client:  sender,
	}
	code := "BAD_REQUEST"
	ev := PostHogEvent{Name: PostHogEventRecurringPaymentFailed, UserID: uuid.New(), AppName: constants.AppNameDailyStory, AmountPaise: 29900, ErrorCode: &code, EntityTag: "autopay_mandate_id", EntityID: "m-1"}
	return p, sender, ev
}

func TestPostHogPublishSendsTheEventWithItsProperties(t *testing.T) {
	p, sender, ev := postHogFixture()
	user := &userModels.User{Metadata: map[string]interface{}{"state_id": "mh", "language_code": "hi"}}
	p.Publish(ev, user)
	if len(sender.sent) != 1 {
		t.Fatalf("sent %d", len(sender.sent))
	}
	got := sender.sent[0]
	if got.host != "https://ph.example" || got.key != "key" || got.event != PostHogEventRecurringPaymentFailed || got.distinctID != ev.UserID.String() {
		t.Fatalf("sent %+v", got)
	}
	if got.props["amount"] != 299.0 || got.props["app_name"] != constants.AppNameDailyStory || got.props["error_code"] != "BAD_REQUEST" || got.props["state_id"] != "mh" || got.props["language_code"] != "hi" {
		t.Fatalf("props = %v", got.props)
	}
}

func TestPostHogPublishLooksTheUserUpOnlyWhenGivenNone(t *testing.T) {
	p, sender, ev := postHogFixture()
	lookups := 0
	p.FindUser = func(uuid.UUID) (*userModels.User, error) {
		lookups++
		return &userModels.User{Metadata: map[string]interface{}{"state_id": "ka"}}, nil
	}
	p.Publish(ev, nil)
	if lookups != 1 || sender.sent[0].props["state_id"] != "ka" {
		t.Fatalf("lookups=%d props=%v", lookups, sender.sent[0].props)
	}
}

func TestPostHogPublishStopsEarlyAndNeverPanics(t *testing.T) {
	t.Run("no config", func(t *testing.T) {
		p, sender, ev := postHogFixture()
		p.Configs = fakePostHogConfigs{err: gorm.ErrRecordNotFound}
		p.Publish(ev, nil)
		if len(sender.sent) != 0 {
			t.Fatal("sent without a config")
		}
	})
	t.Run("inactive config", func(t *testing.T) {
		p, sender, ev := postHogFixture()
		p.Configs = fakePostHogConfigs{cfg: &posthogModels.PostHogConfig{Host: "h", APIKey: "k"}}
		p.Publish(ev, nil)
		if len(sender.sent) != 0 {
			t.Fatal("sent with an inactive config")
		}
	})
	t.Run("the send fails: reported, not returned", func(t *testing.T) {
		p, sender, ev := postHogFixture()
		sender.err = errors.New("posthog 500")
		p.Publish(ev, nil)
		if len(sender.sent) != 1 {
			t.Fatal("the send was not attempted")
		}
	})
}
