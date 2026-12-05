package notification

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"go-backend/pkg/utils"
)

func TestHashPhone(t *testing.T) {
	// SHA256 of "16505551212", the example in Meta's customer information parameters.
	if got := HashPhone("+1 (650) 555-1212"); got != "e323ec626319ca94ee8bff2e4c87cf613be6ea19919ed1364124e16807ab3176" {
		t.Fatalf("Meta's example hashes to %s", got)
	}
	for in, want := range map[string]string{
		"+919876543210": "919876543210", "919876543210": "919876543210", "9876543210": "919876543210",
		"09876543210": "919876543210", " +91 98765-43210 ": "919876543210", "9123456789": "919123456789",
		"+6591234567": "6591234567", "": "", "12345": "", "987654321": "",
	} {
		if got := NormalizePhone(in); got != want {
			t.Errorf("NormalizePhone(%q) = %q, want %q", in, got, want)
		}
	}
	if HashPhone("") != "" {
		t.Error("no phone, no hash")
	}
}

func TestAppDataTrackingFlags(t *testing.T) {
	extInfo := make([]interface{}, 16)
	for i := range extInfo {
		extInfo[i] = "saved"
	}
	saved := func(advertiser string) utils.Metadata {
		return utils.Metadata{"app_data": map[string]interface{}{
			"advertiser_tracking_enabled": advertiser, "application_tracking_enabled": "False", "extinfo": extInfo,
		}}
	}
	for name, c := range map[string]struct {
		metadata   utils.Metadata
		advertiser int
	}{
		"nothing saved":             {nil, 1},
		"saved True":                {saved("True"), 1},
		"saved advertiser False":    {saved("False"), 0},
		"app_data of another shape": {utils.Metadata{"app_data": "junk"}, 1},
	} {
		got := AppDataFromUserMetadata(c.metadata)
		if got.ApplicationTrackingEnabled != 1 || got.AdvertiserTrackingEnabled != c.advertiser {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := AppDataFromUserMetadata(saved("True")); len(got.ExtInfo) != 16 || got.ExtInfo[0] != "saved" {
		t.Errorf("the saved extinfo is kept, got %v", got.ExtInfo)
	}
	noExtInfo := utils.Metadata{"app_data": map[string]interface{}{"advertiser_tracking_enabled": "True"}}
	if got := AppDataFromUserMetadata(noExtInfo); len(got.ExtInfo) != 16 {
		t.Errorf("without a saved extinfo the fallback is sent, got %v", got.ExtInfo)
	}
	truncated := utils.Metadata{"app_data": map[string]interface{}{"extinfo": []interface{}{"a2", "pkg"}}}
	if got := AppDataFromUserMetadata(truncated); len(got.ExtInfo) != 16 || got.ExtInfo[0] != "a2" {
		t.Errorf("a truncated extinfo is replaced by the fallback, got %v", got.ExtInfo)
	}
}

func TestAMalformedExtInfoDoesNotUndoTheAdvertiserOptOut(t *testing.T) {
	got := AppDataFromUserMetadata(utils.Metadata{"app_data": map[string]interface{}{
		"advertiser_tracking_enabled": "False", "extinfo": []interface{}{"a2", 24},
	}})
	if got.AdvertiserTrackingEnabled != 0 || len(got.ExtInfo) != 16 {
		t.Errorf("%+v", got)
	}
}

func TestDeviceIDsFromUserMetadata(t *testing.T) {
	saved := func(advertiser, madID string) utils.Metadata {
		return utils.Metadata{"app_data": map[string]interface{}{"advertiser_tracking_enabled": advertiser, "madid": madID, "anon_id": "XZ1"}}
	}
	for name, c := range map[string]struct {
		metadata utils.Metadata
		want     DeviceIDs
	}{
		"nothing saved":             {nil, DeviceIDs{}},
		"tracking on":               {saved("True", "ad-1"), DeviceIDs{MadID: "ad-1", AnonID: "XZ1"}},
		"opted out":                 {saved("False", "ad-1"), DeviceIDs{AnonID: "XZ1"}},
		"deleted advertising ID":    {saved("True", "00000000-0000-0000-0000-000000000000"), DeviceIDs{AnonID: "XZ1"}},
		"app_data of another shape": {utils.Metadata{"app_data": "junk"}, DeviceIDs{}},
	} {
		if got := DeviceIDsFromUserMetadata(c.metadata, AppDataFromUserMetadata(c.metadata)); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}

	body, err := json.Marshal(NewAppEventData(MetaEventParams{DeviceIDs: DeviceIDs{MadID: "ad-1", AnonID: "XZ1"}}).UserData)
	if err != nil || !strings.Contains(string(body), `"madid":"ad-1","anon_id":"XZ1"`) {
		t.Errorf("the IDs are sent unhashed: %s %v", body, err)
	}
}

func TestAppDataIsSentOnlyForAppEvents(t *testing.T) {
	for source, want := range map[string]bool{"app": true, "website": false} {
		event := NewAppEventData(MetaEventParams{ActionSource: source})
		body, err := json.Marshal(conversionAPIEvent{AppData: event.AppData})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(body), `"application_tracking_enabled":1`); got != want {
			t.Errorf("%s: %s", source, body)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSendEventKeepsTheTokenOutOfTheURLAndErrors(t *testing.T) {
	const token = "secret-token"
	event := MetaEventData{DatasetID: "123", AccessToken: token, EventName: "Purchase"}
	var sent *http.Request
	client := &MetaDatasetClient{httpClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent = r
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"events_received":1}`))}, nil
	})}}
	if err := client.SendEvent(event); err != nil {
		t.Fatal(err)
	}
	if got := sent.Header.Get("Authorization"); got != "Bearer "+token {
		t.Errorf("Authorization = %q", got)
	}
	if strings.Contains(sent.URL.String(), token) {
		t.Errorf("the token is in the URL: %s", sent.URL)
	}

	client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") })
	err := client.SendEvent(event)
	if err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("a network error must not quote the token: %v", err)
	}
}
