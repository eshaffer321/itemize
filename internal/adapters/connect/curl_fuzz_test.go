package connect

import (
	"strings"
	"testing"
)

// FuzzParseCurlCommand exercises Windows cmd detection, POSIX/bash tokenization,
// ANSI-C decoding, and CR/LF header rejection on arbitrary strings.
func FuzzParseCurlCommand(f *testing.F) {
	f.Add("")
	f.Add(`curl 'https://example.com/api' -H 'cookie: session=abc' -H 'X-Test: 1' -A 'UA'`)
	f.Add(`curl --url="https://example.com" --cookie="a=1; b=2" --header="Accept: */*"`)
	f.Add(`curl "https://example.com" ^"cookie: a=1^"`)
	f.Add("curl 'https://example.com' \\\n -b 'a=1'")
	f.Add(`curl $'https://example.com/\x2f\u0041\U00000042\''`)
	f.Add(`curl -H $'cookie: a=1\r\nEvil: 2'`)
	f.Add(`curl 'unterminated`)
	f.Add(`curl "unterminated\`)
	f.Add(`curl $'\x`)
	f.Add(`curl $'\U`)
	f.Add("curl --data-raw '{\"p\":\"^\"}' -H 'cookie: s=1' https://example.com")

	f.Fuzz(func(t *testing.T, raw string) {
		parsed, err := parseCurlCommand(raw)
		if err != nil {
			return
		}
		if parsed == nil {
			t.Fatalf("parseCurlCommand returned (nil, nil)")
		}
		for i, c := range parsed.Cookies {
			if strings.ContainsAny(c.Value, "\r\n") {
				t.Fatalf("cookie[%d] contains CR/LF: %q", i, c.Value)
			}
		}
		for i, h := range parsed.Headers {
			if strings.ContainsAny(h.Name, "\r\n") || strings.ContainsAny(h.Value, "\r\n") {
				t.Fatalf("header[%d] contains CR/LF: %q: %q", i, h.Name, h.Value)
			}
		}
		// Ensure wrapper also handles the same input without panicking or leaking CR/LF.
		if cookie, err := extractCookieFromCurl(raw); err == nil && strings.ContainsAny(cookie, "\r\n") {
			t.Fatalf("extractCookieFromCurl returned CR/LF: %q", cookie)
		}
	})
}
