package paymentanalytics

import (
	"net/netip"

	"go-backend/pkg/utils"
)

// MetadataKeyClientIP is the key, in the metadata of a payment record (autopay_mandates, recurring_payments), holding
// the user's IP address at checkout. Meta events of that payment carry it: they are sent from webhooks and crons, whose
// own requests are not the user's.
const MetadataKeyClientIP = "client_ip_address"

// carrierGradeNAT (RFC 6598) is shared address space that hosting networks use internally; netip does not count it as
// private.
var carrierGradeNAT = netip.MustParsePrefix("100.64.0.0/10")

// SaveClientIP stores the checkout request's IP in the payment record's metadata. Only a public address is stored; a
// private or loopback one would be a proxy or our own network, not the user.
func SaveClientIP(metadata utils.Metadata, ip string) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || carrierGradeNAT.Contains(addr) {
		return
	}
	metadata[MetadataKeyClientIP] = addr.String()
}

// ClientIP returns the checkout IP saved in a payment record's metadata, empty when there is none.
func ClientIP(metadata utils.Metadata) string {
	ip, _ := metadata[MetadataKeyClientIP].(string)
	return ip
}
