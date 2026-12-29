package auth

import "testing"

func TestHasTokenWhitespace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token string
		want  bool
	}{
		{name: "clean JWT", token: "header.payload.signature"},
		{name: "trailing LF", token: "header.payload.signature\n", want: true},
		{name: "trailing CRLF", token: "header.payload.signature\r\n", want: true},
		{name: "embedded LF", token: "header.pay\nload.signature", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasTokenWhitespace(tc.token); got != tc.want {
				t.Fatalf("HasTokenWhitespace(%q) = %v, want %v", tc.token, got, tc.want)
			}
		})
	}
}
