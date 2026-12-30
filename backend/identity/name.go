package identity

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

func allowed(r rune, byUS bool) bool {
	if r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
		return true
	}
	return !byUS && (r == ' ' || r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r))
}

func CleanSearch(value string, byUS bool) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if allowed(r, byUS) {
			return r
		}
		return -1
	}, value))
}

func ValidName(value string) bool {
	if strings.Trim(value, " ") == "" {
		return false
	}
	for _, r := range value {
		if !allowed(r, false) {
			return false
		}
	}
	return true
}

func ValidRegistrationName(value string) bool {
	length := utf8.RuneCountInString(strings.Trim(value, " "))
	return length >= 5 && utf8.RuneCountInString(value) <= 40 && ValidName(value)
}
