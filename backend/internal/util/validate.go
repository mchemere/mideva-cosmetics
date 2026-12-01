package util

import (
	"net/mail"
	"regexp"
	"strings"
	"time"
)

var phoneRe = regexp.MustCompile(`^[0-9+\-\s]{7,20}$`)

func Clean(s string) string { return strings.TrimSpace(s) }

func ValidEmail(email string) bool {
	if email == "" {
		return true
	}
	_, err := mail.ParseAddress(email)
	return err == nil
}

func ValidPhone(phone string) bool {
	phone = strings.TrimSpace(phone)
	return phone != "" && phoneRe.MatchString(phone)
}

// NormalizeTime parses common time strings and normalizes them to 24-hour HH:MM.
func NormalizeTime(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	upper := strings.ToUpper(s)
	if !strings.ContainsAny(upper, "AP") {
		if idx := strings.IndexByte(upper, ':'); idx == 1 {
			upper = "0" + upper
		}
	}
	for _, layout := range []string{"15:04", "15:04:05", "3:04 PM", "3:04PM", "3 PM", "3PM"} {
		if t, err := time.Parse(layout, upper); err == nil {
			return t.Format("15:04"), true
		}
	}
	return "", false
}
