package platform

import (
	"net/http"
	"strings"
	"unicode/utf8"
)

func ValidLabel(s string) bool {
	return len(s) <= 128 && utf8.ValidString(s) && strings.TrimSpace(s) != "" && !strings.ContainsAny(s, "\x00\r\n")
}

// UserID validates the identifier while preserving the value stored as its owner.
func UserID(headers http.Header) (string, bool) {
	values := headers.Values("X-User-Id")
	if len(values) != 1 || !ValidLabel(values[0]) {
		return "", false
	}
	return values[0], true
}
