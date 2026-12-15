package handlers_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/eshaffer321/itemize/internal/api/handlers"
)

func TestParseBoolParam(t *testing.T) {
	tests := []struct {
		name       string
		query      string
		defaultVal bool
		want       bool
	}{
		{"empty uses true default", "", true, true},
		{"empty uses false default", "", false, false},
		{"true", "?flag=true", false, true},
		{"false", "?flag=false", true, false},
		{"1", "?flag=1", false, true},
		{"0", "?flag=0", true, false},
		{"TRUE uppercase", "?flag=TRUE", false, true},
		{"FALSE uppercase", "?flag=FALSE", true, false},
		{"t shorthand", "?flag=t", false, true},
		{"f shorthand", "?flag=f", true, false},
		{"trimmed whitespace", "?flag=%20false%20", true, false},
		{"garbage preserves true default", "?flag=garbage", true, true},
		{"garbage preserves false default", "?flag=garbage", false, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/test"+tc.query, nil)
			got := handlers.ParseBoolParam(req, "flag", tc.defaultVal)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestParseOptionalBoolParam(t *testing.T) {
	t.Run("absent or blank returns nil without error", func(t *testing.T) {
		for _, q := range []string{"", "?dry_run=", "?dry_run=%20%20"} {
			req := httptest.NewRequest(http.MethodGet, "/test"+q, nil)
			got, err := handlers.ParseOptionalBoolParam(req, "dry_run")
			assert.NoError(t, err, q)
			assert.Nil(t, got, q)
		}
	})

	t.Run("valid booleans return pointer value", func(t *testing.T) {
		for _, tc := range []struct {
			query string
			want  bool
		}{
			{"?dry_run=true", true},
			{"?dry_run=false", false},
			{"?dry_run=1", true},
			{"?dry_run=0", false},
			{"?dry_run=%20FALSE%20", false},
		} {
			req := httptest.NewRequest(http.MethodGet, "/test"+tc.query, nil)
			got, err := handlers.ParseOptionalBoolParam(req, "dry_run")
			assert.NoError(t, err, tc.query)
			if assert.NotNil(t, got, tc.query) {
				assert.Equal(t, tc.want, *got, tc.query)
			}
		}
	})

	t.Run("invalid boolean returns error", func(t *testing.T) {
		for _, q := range []string{"?dry_run=invalid", "?dry_run=yes"} {
			req := httptest.NewRequest(http.MethodGet, "/test"+q, nil)
			got, err := handlers.ParseOptionalBoolParam(req, "dry_run")
			assert.Error(t, err, q)
			assert.Nil(t, got, q)
		}
	})
}
