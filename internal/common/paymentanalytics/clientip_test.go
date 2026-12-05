package paymentanalytics

import (
	"testing"

	"go-backend/pkg/utils"
)

func TestSaveClientIPKeepsOnlyPublicAddresses(t *testing.T) {
	for ip, want := range map[string]string{
		"49.36.10.5": "49.36.10.5", "2405:201:1::7": "2405:201:1::7", "::ffff:49.36.10.5": "49.36.10.5",
		"": "", "not-an-ip": "", "127.0.0.1": "", "10.1.2.3": "", "192.168.0.9": "", "::1": "", "fe80::1": "", "fd00::1": "", "100.64.1.5": "",
	} {
		meta := utils.Metadata{}
		SaveClientIP(meta, ip)
		if got := ClientIP(meta); got != want {
			t.Errorf("SaveClientIP(%q) kept %q, want %q", ip, got, want)
		}
	}
	if got := ClientIP(nil); got != "" {
		t.Errorf("nil metadata gave %q", got)
	}
}

func TestMetaPublishSendsTheCheckoutIP(t *testing.T) {
	p, _, sender, ev := metaFixture()
	ev.ClientIP = "49.36.10.5"
	p.Publish(ev, nil)
	if len(sender.sent) != 1 || sender.sent[0].UserData.ClientIPAddress != "49.36.10.5" {
		t.Fatalf("sent %+v", sender.sent)
	}
}
