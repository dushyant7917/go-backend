package utils

import (
	"strings"
	"unicode/utf8"
)

// FirstNonEmpty returns the first non-empty string, or "" when all are empty.
func FirstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// Truncate shortens s to at most n bytes without cutting a multi-byte character in half (a half character is invalid
// UTF-8, which PostgreSQL rejects), for values stored in bounded columns.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Deref returns *p, or "" when p is nil.
func Deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// IndiaCountryCode is the calling code of India, the country our users are in.
const IndiaCountryCode = "91"

// E164Phone joins a user's country code (stored as "91" or "+91") and national number into "+919876543210". An Indian
// number's leading trunk "0" is not part of it and is dropped; other numbers keep theirs, as in some countries (Italy)
// it belongs to the number.
func E164Phone(countryCode, phone string) string {
	code := strings.TrimPrefix(strings.TrimSpace(countryCode), "+")
	national := strings.TrimSpace(phone)
	if code == IndiaCountryCode {
		national = strings.TrimLeft(national, "0")
	}
	return "+" + code + national
}
