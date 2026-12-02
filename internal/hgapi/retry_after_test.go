package hgapi

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestRateLimitRetryAfterSurvivesHTTPClassification(t *testing.T) {
	fallback := 3 * time.Second
	futureDate := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	for _, tc := range []struct {
		name   string
		header string
		check  func(time.Duration) bool
	}{
		{name: "delta seconds", header: "30", check: func(got time.Duration) bool { return got == 30*time.Second }},
		{name: "HTTP date", header: futureDate, check: func(got time.Duration) bool { return got >= 25*time.Second && got <= 30*time.Second }},
		{name: "case-insensitive header", header: "2", check: func(got time.Duration) bool { return got == 2*time.Second }},
		{name: "missing header uses fallback", check: func(got time.Duration) bool { return got == fallback }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{}
			if tc.header != "" {
				key := "Retry-After"
				if tc.name == "case-insensitive header" {
					key = "rEtRy-AfTeR"
				}
				headers[key] = tc.header
			}
			_, err := readResponse(&Response{StatusCode: 429, Headers: headers})
			if !errors.Is(err, ErrRateLimited) {
				t.Fatalf("HTTP 429 lost rate-limit classification: %v", err)
			}
			if got := RetryAfter(err, fallback); !tc.check(got) {
				t.Fatalf("RetryAfter = %v, header %q", got, tc.header)
			}
		})
	}
}
