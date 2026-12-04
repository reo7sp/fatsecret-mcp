package fatsecretcookie

import (
	"errors"
	"net/http"
	"strings"
)

var ErrRejected = errors.New("FatSecret session expired or was rejected")

const Name = ".FSASPXAUTH"

// Auth holds the value of the FatSecret forms authentication cookie.
type Auth string

// Parse accepts a value copied from browser storage or a Cookie request header.
func Parse(input string) (Auth, error) {
	if len(input) > 8192 || strings.ContainsAny(input, "\r\n") {
		return "", errors.New("invalid FatSecret cookie input")
	}

	value := strings.TrimSpace(input)
	hasPrefix := len(value) >= 7 && strings.EqualFold(value[:7], "Cookie:")
	if hasPrefix {
		value = strings.TrimSpace(value[7:])
	}
	if hasPrefix || strings.ContainsAny(value, ";=") {
		var found bool
		var authValue string
		for field := range strings.SplitSeq(value, ";") {
			name, candidate, ok := strings.Cut(strings.TrimSpace(field), "=")
			if !ok || name != Name {
				continue
			}
			if found {
				return "", errors.New("duplicate .FSASPXAUTH cookie")
			}
			found = true
			authValue = candidate
		}
		value = authValue
	}

	cookie := Auth(value)
	if !cookie.Valid() {
		return "", errors.New("expected a valid .FSASPXAUTH cookie value")
	}

	return cookie, nil
}

func (auth Auth) Valid() bool {
	cookie := http.Cookie{Name: Name, Value: string(auth)}

	return auth != "" && !strings.ContainsAny(string(auth), " =") && cookie.Valid() == nil
}
