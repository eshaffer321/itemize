package handlers

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	apprules "github.com/eshaffer321/itemize/internal/application/rules"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

func TestRulesHandler_ListAndAccept(t *testing.T) {
	testenv.Isolate(t)

	t.Run("returns 503 when rulesService is nil", func(t *testing.T) {
		h := NewRulesHandler(nil, nil)

		recList := httptest.NewRecorder()
		h.List(recList, httptest.NewRequest(http.MethodGet, "/api/rules", nil))
		assert.Equal(t, http.StatusServiceUnavailable, recList.Code)

		reqAccept := httptest.NewRequest(http.MethodPost, "/api/rules", strings.NewReader(`{"exact":"milk","category":"Groceries"}`))
		reqAccept.Header.Set("Content-Type", "application/json")
		recAccept := httptest.NewRecorder()
		h.Accept(recAccept, reqAccept)
		assert.Equal(t, http.StatusServiceUnavailable, recAccept.Code)
	})

	t.Run("GET /api/rules returns 200 with empty slice and omits host paths", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		svc, err := apprules.NewService(&config.Config{ConfigPath: cfgPath}, cfgPath)
		require.NoError(t, err)

		h := NewRulesHandler(svc, slog.New(slog.DiscardHandler))
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/rules", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.NotContains(t, rec.Body.String(), dir)

		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.NotNil(t, raw["rules"])

		var resp dto.RulesListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Valid)
		assert.Empty(t, resp.Rules)
		assert.Equal(t, dto.RulesCountResponse{}, resp.Counts)
	})

	t.Run("GET /api/rules returns 200 with valid=false on invalid existing config rule", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{
					{Regex: "[unclosed", Category: "Pets"},
				},
			},
		}
		svc, err := apprules.NewService(cfg, filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, err)

		h := NewRulesHandler(svc, slog.New(slog.DiscardHandler))
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/rules", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.RulesListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.False(t, resp.Valid)
		assert.Contains(t, resp.Error, "invalid regex")
		require.Len(t, resp.Rules, 1)
		assert.Equal(t, dto.RuleMatchTypeRegex, resp.Rules[0].MatchType)
	})

	t.Run("POST /api/rules enforces 415, 413, 400, 201, 409, and 422 contracts", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("categorizer:\n  rules: []\n"), 0600))

		svc, err := apprules.NewService(config.LoadOrEnv_WithPath(cfgPath), cfgPath)
		require.NoError(t, err)
		h := NewRulesHandler(svc, slog.New(slog.DiscardHandler))

		// 415 on missing Content-Type
		rec415 := httptest.NewRecorder()
		h.Accept(rec415, httptest.NewRequest(http.MethodPost, "/api/rules", strings.NewReader(`{"exact":"milk","category":"Groceries"}`)))
		assert.Equal(t, http.StatusUnsupportedMediaType, rec415.Code)

		// 413 on oversized body
		oversized := `{"exact":"` + strings.Repeat("a", maxJSONRequestBytes+100) + `","category":"Groceries"}`
		req413 := httptest.NewRequest(http.MethodPost, "/api/rules", strings.NewReader(oversized))
		req413.Header.Set("Content-Type", "application/json")
		rec413 := httptest.NewRecorder()
		h.Accept(rec413, req413)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec413.Code)

		// 400 on unknown fields (including regex or client-supplied path), trailing JSON, bad inputs, or env placeholders
		t.Setenv("OPENAI_API_KEY", "sk-secret-never-echo")
		for _, body := range []string{
			`{"regex":"milk","category":"Groceries"}`,
			`{"exact":"milk","category":"Groceries","config_path":"/etc/passwd"}`,
			`{"exact":"milk","category":"Groceries"}{"extra":1}`,
			`{"category":"Groceries"}`,
			`{"exact":"milk","contains":"milk","category":"Groceries"}`,
			`{"exact":"milk","category":""}`,
			`{"exact":"milk\nnext","category":"Groceries"}`,
			`{"exact":"milk","provider":"invalid","category":"Groceries"}`,
			`{"exact":"${OPENAI_API_KEY}","category":"Groceries"}`,
			`{"contains":"$HOME","category":"Groceries"}`,
		} {
			req := httptest.NewRequest(http.MethodPost, "/api/rules", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.Accept(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", body)
			assert.NotContains(t, rec.Body.String(), "sk-secret-never-echo")
		}

		// 201 Created on valid rule
		req201 := httptest.NewRequest(http.MethodPost, "/api/rules", strings.NewReader(`{"contains":"sparkling water","provider":"costco","category":"Beverages"}`))
		req201.Header.Set("Content-Type", "application/json")
		rec201 := httptest.NewRecorder()
		h.Accept(rec201, req201)
		require.Equal(t, http.StatusCreated, rec201.Code)

		var created dto.AcceptRuleResponse
		require.NoError(t, json.Unmarshal(rec201.Body.Bytes(), &created))
		assert.Equal(t, dto.RuleItemResponse{
			Index:     1,
			MatchType: dto.RuleMatchTypeContains,
			Pattern:   "sparkling water",
			Provider:  "costco",
			Category:  "Beverages",
		}, created.Rule)
		assert.Equal(t, dto.RulesCountResponse{Total: 1, Contains: 1}, created.Counts)

		// 409 Conflict on duplicate rule
		req409 := httptest.NewRequest(http.MethodPost, "/api/rules", strings.NewReader(`{"contains":"SPARKLING WATER","provider":"Costco","category":"Groceries"}`))
		req409.Header.Set("Content-Type", "application/json")
		rec409 := httptest.NewRecorder()
		h.Accept(rec409, req409)
		require.Equal(t, http.StatusConflict, rec409.Code)
		var dupErr dto.APIError
		require.NoError(t, json.Unmarshal(rec409.Body.Bytes(), &dupErr))
		assert.Equal(t, dto.ErrCodeConflict, dupErr.Code)

		// 422 validation_error when config.yaml on disk has non-list categorizer.rules (file left untouched, no host path leaked)
		badYAML := "categorizer:\n  rules: \"not-a-list\"\n"
		require.NoError(t, os.WriteFile(cfgPath, []byte(badYAML), 0600))

		req422 := httptest.NewRequest(http.MethodPost, "/api/rules", strings.NewReader(`{"exact":"oat milk","category":"Groceries"}`))
		req422.Header.Set("Content-Type", "application/json")
		rec422 := httptest.NewRecorder()
		h.Accept(rec422, req422)
		require.Equal(t, http.StatusUnprocessableEntity, rec422.Code)
		assert.NotContains(t, rec422.Body.String(), dir)
		var valErr dto.APIError
		require.NoError(t, json.Unmarshal(rec422.Body.Bytes(), &valErr))
		assert.Equal(t, dto.ErrCodeValidation, valErr.Code)

		afterBad, readErr := os.ReadFile(cfgPath)
		require.NoError(t, readErr)
		assert.Equal(t, badYAML, string(afterBad))
	})

	t.Run("returns 500 without leaking host paths on unexpected write failure", func(t *testing.T) {
		dir := t.TempDir()
		dirAsConfig := filepath.Join(dir, "config.yaml")
		require.NoError(t, os.MkdirAll(dirAsConfig, 0755))

		svc, err := apprules.NewService(&config.Config{}, dirAsConfig)
		require.NoError(t, err)
		h := NewRulesHandler(svc, slog.New(slog.DiscardHandler))

		req := httptest.NewRequest(http.MethodPost, "/api/rules", strings.NewReader(`{"exact":"milk","category":"Groceries"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Accept(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), dir)
	})
}
