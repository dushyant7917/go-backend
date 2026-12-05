package notification

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"go-backend/pkg/utils"
)

var nonDigits = regexp.MustCompile(`\D`)

// HashPhone hashes a phone number with SHA256 for Meta Conversions API (empty when there is no usable number).
func HashPhone(phone string) string {
	normalized := NormalizePhone(phone)
	if normalized == "" {
		return ""
	}

	hash := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(hash[:])
}

// NormalizePhone returns the form Meta wants hashed: digits only (no "+", spaces or leading zeros) with the country
// code exactly once, e.g. 919876543210. A number starting with "+" already has its country code; without it, a
// 10 digit number is taken to be Indian, anything longer to carry its country code already, and anything shorter is
// unusable (its country is unknown).
func NormalizePhone(phone string) string {
	phone = strings.TrimSpace(phone)
	digits := strings.TrimLeft(nonDigits.ReplaceAllString(phone, ""), "0")
	hasCountryCode := strings.HasPrefix(phone, "+")
	if len(digits) < 8 || (!hasCountryCode && len(digits) < 10) {
		if phone != "" {
			fmt.Println("[Meta Dataset] Invalid phone number, sending the event without it")
		}
		return ""
	}
	if !hasCountryCode && len(digits) == 10 {
		return utils.IndiaCountryCode + digits
	}
	return digits
}

// GenerateEventID generates a deterministic event_id for deduplication using a source ID and timestamp
func GenerateEventID(sourceID string, timestamp int64) string {
	base := fmt.Sprintf("%s:%d", sourceID, timestamp)
	hash := sha256.Sum256([]byte(base))
	return hex.EncodeToString(hash[:])
}
