package middleware

import (
	"errors"
	"strings"
	"testing"
)

// FuzzNormalizeAllowedOrigins verifies error sentinel discipline, canonical
// output invariants, uniqueness, and idempotence on arbitrary origin lists.
func FuzzNormalizeAllowedOrigins(f *testing.F) {
	f.Add("http://localhost:3000", "HTTPS://Example.COM:443", "http://[::1]:00080")
	f.Add("http://[::ffff:127.0.0.1]:3000", "tauri://localhost", "   ")
	f.Add("*", "null", "https://example.com/path")
	f.Add("https://user:pass@example.com", "https://example.com?x=1", "https://example.com#frag")
	f.Add("https://example.com:", "https://example.com:70000", "https://exa%41mple.com")
	f.Add(`https://example.com\`, "http://[127.0.0.1]:3000", "1http://example.com")
	f.Add("http://00000000:100", "HTTPS://a00.000:443", "aaaa://0::01")

	f.Fuzz(func(t *testing.T, a, b, c string) {
		in := []string{a, b, c}
		got, err := NormalizeAllowedOrigins(in)
		if err != nil {
			if !errors.Is(err, ErrInvalidOrigin) {
				t.Fatalf("expected ErrInvalidOrigin, got %v", err)
			}
			return
		}
		if got == nil {
			t.Fatalf("non-nil input returned nil slice")
		}
		seen := make(map[string]bool, len(got))
		for i, o := range got {
			if o == "" {
				t.Fatalf("origin[%d] is empty", i)
			}
			if strings.EqualFold(o, "null") {
				t.Fatalf("origin[%d] accepted null: %q", i, o)
			}
			if strings.ContainsAny(o, "*?#%\\") {
				t.Fatalf("origin[%d] contains forbidden char: %q", i, o)
			}
			for j := 0; j < len(o); j++ {
				if o[j] <= 0x20 || o[j] >= 0x7f {
					t.Fatalf("origin[%d] contains invalid byte 0x%02x: %q", i, o[j], o)
				}
			}
			if seen[o] {
				t.Fatalf("origin[%d] is duplicated: %q", i, o)
			}
			seen[o] = true
		}

		// Normalization must be idempotent.
		again, err := NormalizeAllowedOrigins(got)
		if err != nil {
			t.Fatalf("re-normalizing accepted output failed: %v (output=%q)", err, got)
		}
		if len(again) != len(got) {
			t.Fatalf("idempotence length mismatch: %q vs %q", got, again)
		}
		for i := range got {
			if again[i] != got[i] {
				t.Fatalf("idempotence mismatch at %d: %q vs %q", i, got[i], again[i])
			}
		}
	})
}
