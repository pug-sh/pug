package spec

import (
	"reflect"
	"testing"
)

func TestMessageUnsubscribeHeaders(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want map[string]string
	}{
		{"no link", "", nil},
		// RFC 8058 allows only https, and Cloudflare refuses an email whose header
		// has a plain http link.
		{"plain http", "http://localhost:3000/u?token=t", nil},
		{"line break", "https://api.example.com/u\r\nBcc: someone@example.com", nil},
		{"https", "https://api.example.com/u?token=t", map[string]string{
			"List-Unsubscribe":      "<https://api.example.com/u?token=t>",
			"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		}},
		{"upper case scheme", "HTTPS://api.example.com/u?token=t", map[string]string{
			"List-Unsubscribe":      "<https://api.example.com/u?token=t>",
			"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Message{UnsubscribeURL: tc.url}.UnsubscribeHeaders()
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("UnsubscribeHeaders() = %v, want %v", got, tc.want)
			}
		})
	}
}
