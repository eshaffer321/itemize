package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/owners"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

const testHouseholdGraphQLResponse = `{"data":{"myHousehold":{"id":"hh-1","name":"Shaffer Household","users":[{"id":"u-1","name":"Erick Shaffer","displayName":"Erick","email":"erick@example.com"},{"id":"u-2","name":"jane@example.com","displayName":"jane@example.com","email":"jane@example.com"},{"id":"","name":"Ignored Empty ID"}]}}}`

const testAmbiguousHouseholdGraphQLResponse = `{"data":{"myHousehold":{"id":"hh-2","name":"Dup Household","users":[{"id":"u-a","name":"Alex One","displayName":"Alex","email":"alex1@example.com"},{"id":"u-b","name":"Alex Two","displayName":"Alex","email":"alex2@example.com"}]}}}`

const testEmptyHouseholdGraphQLResponse = `{"data":{"myHousehold":{"id":"hh-empty","name":"Empty Household","users":[]}}}`

func newTestOwnersMonarchClient(t *testing.T, status int, body string) *monarch.Client {
	t.Helper()
	mClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: "https://monarch.test",
		Cookie:  "session_id=test",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		},
	})
	require.NoError(t, err)
	return mClient
}

func withTargetParam(r *http.Request, target string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("target", target)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
}

func TestOwnersHandler_List(t *testing.T) {
	t.Run("returns 503 when ownersService or Monarch is unconfigured", func(t *testing.T) {
		hNilSvc := NewOwnersHandler(nil, nil, true)
		rec := httptest.NewRecorder()
		hNilSvc.List(rec, httptest.NewRequest(http.MethodGet, "/api/owners", nil))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

		svc, err := owners.NewService(&config.Config{}, filepath.Join(t.TempDir(), "owners.yaml"), nil)
		require.NoError(t, err)

		hNilMonarch := NewOwnersHandler(svc, nil, true)
		rec2 := httptest.NewRecorder()
		hNilMonarch.List(rec2, httptest.NewRequest(http.MethodGet, "/api/owners", nil))
		assert.Equal(t, http.StatusServiceUnavailable, rec2.Code)

		hNotConfigured := NewOwnersHandler(svc, func() (*monarch.Client, error) {
			return nil, clients.ErrMissingMonarchCookie()
		}, true)
		rec3 := httptest.NewRecorder()
		hNotConfigured.List(rec3, httptest.NewRequest(http.MethodGet, "/api/owners", nil))
		assert.Equal(t, http.StatusServiceUnavailable, rec3.Code)
	})

	t.Run("returns 502 on Monarch auth or upstream errors", func(t *testing.T) {
		svc, err := owners.NewService(&config.Config{}, filepath.Join(t.TempDir(), "owners.yaml"), nil)
		require.NoError(t, err)

		authClient := newTestOwnersMonarchClient(t, http.StatusUnauthorized, `{"error":"unauthorized"}`)
		hAuth := NewOwnersHandler(svc, func() (*monarch.Client, error) { return authClient, nil }, true)
		rec := httptest.NewRecorder()
		hAuth.List(rec, httptest.NewRequest(http.MethodGet, "/api/owners", nil))
		assert.Equal(t, http.StatusBadGateway, rec.Code)
		var authErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&authErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, authErr.Code)

		badGWClient := newTestOwnersMonarchClient(t, http.StatusInternalServerError, `{"error":"boom"}`)
		hGW := NewOwnersHandler(svc, func() (*monarch.Client, error) { return badGWClient, nil }, true)
		rec2 := httptest.NewRecorder()
		hGW.List(rec2, httptest.NewRequest(http.MethodGet, "/api/owners", nil))
		assert.Equal(t, http.StatusBadGateway, rec2.Code)
		var gwErr dto.APIError
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&gwErr))
		assert.Equal(t, dto.ErrCodeBadGateway, gwErr.Code)
	})

	t.Run("returns 500 without leaking local paths on discovery failure", func(t *testing.T) {
		svc, err := owners.NewService(&config.Config{}, filepath.Join(t.TempDir(), "owners.yaml"), func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{}, errors.New("read /Users/secret/home failed")
		})
		require.NoError(t, err)
		mClient := newTestOwnersMonarchClient(t, http.StatusOK, testHouseholdGraphQLResponse)
		h := NewOwnersHandler(svc, func() (*monarch.Client, error) { return mClient, nil }, true)

		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/owners", nil))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), "/Users/secret/home")
	})

	t.Run("returns household members and resolved mappings", func(t *testing.T) {
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{Owner: "Shared"},
				Amazon: config.AmazonConfig{
					AccountOwners: map[string]string{
						"personal": "Erick",
						"wife":     "TypoName",
					},
				},
			},
		}
		svc, err := owners.NewService(cfg, filepath.Join(t.TempDir(), "owners.yaml"), func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{
				CostcoAccounts: []string{""},
				HasWalmart:     true,
				AmazonAccounts: []string{"personal", "wife"},
			}, nil
		})
		require.NoError(t, err)

		mClient := newTestOwnersMonarchClient(t, http.StatusOK, testHouseholdGraphQLResponse)
		h := NewOwnersHandler(svc, func() (*monarch.Client, error) { return mClient, nil }, true)

		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/owners", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.OwnersListResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, "hh-1", resp.Household.ID)
		assert.Equal(t, "Shaffer Household", resp.Household.Name)
		assert.Equal(t, owners.SharedOwnerValue, resp.Household.SharedValue)
		require.Len(t, resp.Household.Members, 2, "empty-ID user must be skipped")
		assert.Equal(t, dto.HouseholdMemberResponse{
			ID:          "u-1",
			Name:        "Erick Shaffer",
			DisplayName: "Erick",
			Email:       "erick@example.com",
			Label:       "Erick (erick@example.com)",
			ConfigValue: "Erick",
		}, resp.Household.Members[0])
		assert.Equal(t, "jane@example.com", resp.Household.Members[1].ConfigValue)

		byTarget := make(map[string]dto.OwnerMappingResponse, len(resp.Mappings))
		for _, m := range resp.Mappings {
			byTarget[m.Target] = m
		}
		assert.Equal(t, owners.StatusOK, byTarget["costco:default"].Status)
		assert.True(t, byTarget["costco:default"].IsShared)
		assert.Equal(t, owners.SharedOwnerValue, byTarget["costco:default"].ResolvedLabel)
		assert.Empty(t, byTarget["costco:default"].ResolvedUserID)
		assert.Equal(t, owners.StatusOK, byTarget["costco"].Status)
		assert.True(t, byTarget["costco"].IsShared)

		assert.Equal(t, owners.StatusUnset, byTarget["walmart"].Status)
		assert.Empty(t, byTarget["walmart"].ConfiguredOwner)

		assert.Equal(t, owners.StatusOK, byTarget["amazon:personal"].Status)
		assert.Equal(t, "u-1", byTarget["amazon:personal"].ResolvedUserID)
		assert.Equal(t, "Erick (erick@example.com)", byTarget["amazon:personal"].ResolvedLabel)

		assert.Equal(t, owners.StatusInvalid, byTarget["amazon:wife"].Status)
		assert.Contains(t, byTarget["amazon:wife"].Error, `unknown Monarch owner "TypoName"`)
	})

	t.Run("serializes empty members and mappings as JSON arrays", func(t *testing.T) {
		svc, err := owners.NewService(&config.Config{}, filepath.Join(t.TempDir(), "owners.yaml"), nil)
		require.NoError(t, err)
		mClient := newTestOwnersMonarchClient(t, http.StatusOK, testEmptyHouseholdGraphQLResponse)
		h := NewOwnersHandler(svc, func() (*monarch.Client, error) { return mClient, nil }, true)

		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/owners", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), `"members":[]`)
		assert.Contains(t, rec.Body.String(), `"mappings":[]`)
	})
}

func TestOwnersHandler_Set(t *testing.T) {
	t.Run("rejects non-loopback bind with 403 without touching owners.yaml or Monarch", func(t *testing.T) {
		ownersPath := filepath.Join(t.TempDir(), "owners.yaml")
		svc, err := owners.NewService(&config.Config{}, ownersPath, nil)
		require.NoError(t, err)

		monarchCalls := 0
		h := NewOwnersHandler(svc, func() (*monarch.Client, error) {
			monarchCalls++
			return nil, errors.New("should not be called")
		}, false)

		req := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(`{"owner":"Shared"}`)), "walmart")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Set(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Equal(t, 0, monarchCalls)
		_, statErr := os.Stat(ownersPath)
		assert.True(t, os.IsNotExist(statErr))
	})

	t.Run("returns 503 when ownersService is nil", func(t *testing.T) {
		h := NewOwnersHandler(nil, nil, true)
		req := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(`{"owner":"Shared"}`)), "walmart")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Set(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("enforces Content-Type, body size limit, strict JSON, and target/owner validation", func(t *testing.T) {
		ownersPath := filepath.Join(t.TempDir(), "owners.yaml")
		svc, err := owners.NewService(&config.Config{}, ownersPath, nil)
		require.NoError(t, err)
		h := NewOwnersHandler(svc, nil, true)

		// Missing Content-Type -> 415
		req415 := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(`{"owner":"Shared"}`)), "walmart")
		rec415 := httptest.NewRecorder()
		h.Set(rec415, req415)
		assert.Equal(t, http.StatusUnsupportedMediaType, rec415.Code)

		// Oversized body >64 KiB -> 413
		bigBody := `{"owner":"` + strings.Repeat("a", maxJSONRequestBytes+10) + `"}`
		req413 := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(bigBody)), "walmart")
		req413.Header.Set("Content-Type", "application/json")
		rec413 := httptest.NewRecorder()
		h.Set(rec413, req413)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec413.Code)

		// Unknown field -> 400
		reqUnknown := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(`{"owner":"Shared","file":"/tmp/evil.yaml"}`)), "walmart")
		reqUnknown.Header.Set("Content-Type", "application/json")
		recUnknown := httptest.NewRecorder()
		h.Set(recUnknown, reqUnknown)
		assert.Equal(t, http.StatusBadRequest, recUnknown.Code)

		// Empty owner -> 400
		reqEmpty := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(`{"owner":"   "}`)), "walmart")
		reqEmpty.Header.Set("Content-Type", "application/json")
		recEmpty := httptest.NewRecorder()
		h.Set(recEmpty, reqEmpty)
		assert.Equal(t, http.StatusBadRequest, recEmpty.Code)

		// Invalid target -> 400
		reqBadTarget := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/amazon:", strings.NewReader(`{"owner":"Shared"}`)), "amazon:")
		reqBadTarget.Header.Set("Content-Type", "application/json")
		recBadTarget := httptest.NewRecorder()
		h.Set(recBadTarget, reqBadTarget)
		assert.Equal(t, http.StatusBadRequest, recBadTarget.Code)

		// Bad percent-encoding in RawPath -> 400
		reqBadPct := httptest.NewRequest(http.MethodPut, "/api/owners/amazon%25ZZ", strings.NewReader(`{"owner":"Shared"}`))
		reqBadPct.URL.RawPath = "/api/owners/amazon%ZZ"
		reqBadPct = withTargetParam(reqBadPct, "amazon%ZZ")
		reqBadPct.Header.Set("Content-Type", "application/json")
		recBadPct := httptest.NewRecorder()
		h.Set(recBadPct, reqBadPct)
		assert.Equal(t, http.StatusBadRequest, recBadPct.Code)
	})

	t.Run("Shared succeeds without Monarch while non-Shared returns 503 when Monarch unconfigured", func(t *testing.T) {
		ownersPath := filepath.Join(t.TempDir(), "owners.yaml")
		svc, err := owners.NewService(&config.Config{}, ownersPath, nil)
		require.NoError(t, err)
		h := NewOwnersHandler(svc, nil, true)

		// Non-Shared with nil Monarch -> 503
		req503 := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/costco", strings.NewReader(`{"owner":"Erick"}`)), "costco")
		req503.Header.Set("Content-Type", "application/json")
		rec503 := httptest.NewRecorder()
		h.Set(rec503, req503)
		assert.Equal(t, http.StatusServiceUnavailable, rec503.Code)

		// Shared with nil Monarch -> 200
		reqOK := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/costco", strings.NewReader(`{"owner":"shared"}`)), "costco")
		reqOK.Header.Set("Content-Type", "application/json")
		recOK := httptest.NewRecorder()
		h.Set(recOK, reqOK)
		require.Equal(t, http.StatusOK, recOK.Code)

		var resp dto.OwnerSetResponse
		require.NoError(t, json.NewDecoder(recOK.Body).Decode(&resp))
		assert.Equal(t, dto.OwnerSetResponse{
			Target:          "costco",
			Provider:        "costco",
			ConfiguredOwner: owners.SharedOwnerValue,
			ResolvedLabel:   owners.SharedOwnerValue,
			IsShared:        true,
		}, resp)
		assert.Equal(t, owners.SharedOwnerValue, svc.ResolveTargetOwner("costco", "", true))
	})

	t.Run("resolves household member, handles percent-encoded target, unknown/ambiguous 400, and Monarch 502", func(t *testing.T) {
		ownersPath := filepath.Join(t.TempDir(), "owners.yaml")
		svc, err := owners.NewService(&config.Config{}, ownersPath, nil)
		require.NoError(t, err)

		mClient := newTestOwnersMonarchClient(t, http.StatusOK, testHouseholdGraphQLResponse)
		h := NewOwnersHandler(svc, func() (*monarch.Client, error) { return mClient, nil }, true)

		// Percent-encoded amazon%3Awife -> resolves jane@example.com
		req := httptest.NewRequest(http.MethodPut, "/api/owners/amazon:wife", strings.NewReader(`{"owner":"JANE@example.com"}`))
		req.URL.RawPath = "/api/owners/amazon%3Awife"
		req = withTargetParam(req, "amazon%3Awife")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Set(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.OwnerSetResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, dto.OwnerSetResponse{
			Target:          "amazon:wife",
			Provider:        "amazon",
			Account:         "wife",
			ConfiguredOwner: "jane@example.com",
			ResolvedLabel:   "jane@example.com",
			ResolvedUserID:  "u-2",
			IsShared:        false,
		}, resp)

		// Unknown owner -> 400
		reqUnknown := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(`{"owner":"Nobody"}`)), "walmart")
		reqUnknown.Header.Set("Content-Type", "application/json")
		recUnknown := httptest.NewRecorder()
		h.Set(recUnknown, reqUnknown)
		assert.Equal(t, http.StatusBadRequest, recUnknown.Code)

		// Ambiguous owner -> 400
		ambClient := newTestOwnersMonarchClient(t, http.StatusOK, testAmbiguousHouseholdGraphQLResponse)
		hAmb := NewOwnersHandler(svc, func() (*monarch.Client, error) { return ambClient, nil }, true)
		reqAmb := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(`{"owner":"Alex"}`)), "walmart")
		reqAmb.Header.Set("Content-Type", "application/json")
		recAmb := httptest.NewRecorder()
		hAmb.Set(recAmb, reqAmb)
		assert.Equal(t, http.StatusBadRequest, recAmb.Code)

		// Empty household -> 502 bad_gateway
		emptyClient := newTestOwnersMonarchClient(t, http.StatusOK, testEmptyHouseholdGraphQLResponse)
		hEmpty := NewOwnersHandler(svc, func() (*monarch.Client, error) { return emptyClient, nil }, true)
		reqEmpty := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(`{"owner":"Erick"}`)), "walmart")
		reqEmpty.Header.Set("Content-Type", "application/json")
		recEmpty := httptest.NewRecorder()
		hEmpty.Set(recEmpty, reqEmpty)
		assert.Equal(t, http.StatusBadGateway, recEmpty.Code)

		// Monarch 401 -> 502 monarch_auth_failed
		authClient := newTestOwnersMonarchClient(t, http.StatusUnauthorized, `{"error":"expired"}`)
		hAuth := NewOwnersHandler(svc, func() (*monarch.Client, error) { return authClient, nil }, true)
		reqAuth := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", strings.NewReader(`{"owner":"Erick"}`)), "walmart")
		reqAuth.Header.Set("Content-Type", "application/json")
		recAuth := httptest.NewRecorder()
		hAuth.Set(recAuth, reqAuth)
		assert.Equal(t, http.StatusBadGateway, recAuth.Code)
		var authErr dto.APIError
		require.NoError(t, json.NewDecoder(recAuth.Body).Decode(&authErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, authErr.Code)
	})

	t.Run("returns sanitized 500 on persistence failure", func(t *testing.T) {
		badOwnersPath := filepath.Join(t.TempDir(), "owners.json") // non-yaml rejected by UpdateAndMergeOwnersInFile
		svc, err := owners.NewService(&config.Config{}, badOwnersPath, nil)
		require.NoError(t, err)
		h := NewOwnersHandler(svc, nil, true)

		req := withTargetParam(httptest.NewRequest(http.MethodPut, "/api/owners/walmart", bytes.NewBufferString(`{"owner":"Shared"}`)), "walmart")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Set(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), badOwnersPath)
	})
}

func TestOwnersHandler_Clear(t *testing.T) {
	t.Run("rejects non-loopback bind with 403 without modifying owners.yaml", func(t *testing.T) {
		ownersPath := filepath.Join(t.TempDir(), "owners.yaml")
		_, err := config.UpdateAndMergeOwnersInFile(&config.Config{}, ownersPath, []config.OwnerUpdate{
			{Provider: "walmart", Owner: "Jane"},
		})
		require.NoError(t, err)
		svc, err := owners.NewService(&config.Config{}, ownersPath, nil)
		require.NoError(t, err)

		h := NewOwnersHandler(svc, nil, false)
		req := withTargetParam(httptest.NewRequest(http.MethodDelete, "/api/owners/walmart", nil), "walmart")
		rec := httptest.NewRecorder()
		h.Clear(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Equal(t, "Jane", svc.ResolveTargetOwner("walmart", "", false))
	})

	t.Run("returns 503 when ownersService is nil", func(t *testing.T) {
		h := NewOwnersHandler(nil, nil, true)
		req := withTargetParam(httptest.NewRequest(http.MethodDelete, "/api/owners/walmart", nil), "walmart")
		rec := httptest.NewRecorder()
		h.Clear(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("clears offline without Monarch and reports config.yaml fallback", func(t *testing.T) {
		ownersPath := filepath.Join(t.TempDir(), "owners.yaml")
		_, err := config.UpdateAndMergeOwnersInFile(&config.Config{}, ownersPath, []config.OwnerUpdate{
			{Provider: "walmart", Owner: "Jane"},
			{Provider: "costco", Owner: "Shared"},
		})
		require.NoError(t, err)
		baseCfg := &config.Config{
			Providers: config.ProvidersConfig{
				Walmart: config.WalmartConfig{Owner: "Erick"},
			},
		}
		svc, err := owners.NewService(baseCfg, ownersPath, nil)
		require.NoError(t, err)
		h := NewOwnersHandler(svc, nil, true)

		// Clear walmart -> exposes base config.yaml fallback "Erick"
		req := withTargetParam(httptest.NewRequest(http.MethodDelete, "/api/owners/walmart", nil), "walmart")
		rec := httptest.NewRecorder()
		h.Clear(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.OwnerClearResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, dto.OwnerClearResponse{
			Target:         "walmart",
			Provider:       "walmart",
			Cleared:        true,
			EffectiveOwner: "Erick",
		}, resp)

		// Clear costco -> no fallback, effective_owner omitted
		req2 := withTargetParam(httptest.NewRequest(http.MethodDelete, "/api/owners/costco", nil), "costco")
		rec2 := httptest.NewRecorder()
		h.Clear(rec2, req2)
		require.Equal(t, http.StatusOK, rec2.Code)
		assert.NotContains(t, rec2.Body.String(), "effective_owner")

		// Invalid target -> 400
		reqBad := withTargetParam(httptest.NewRequest(http.MethodDelete, "/api/owners/nope", nil), "nope")
		recBad := httptest.NewRecorder()
		h.Clear(recBad, reqBad)
		assert.Equal(t, http.StatusBadRequest, recBad.Code)

		// Bad percent-encoding -> 400
		reqBadPct := httptest.NewRequest(http.MethodDelete, "/api/owners/amazon%25ZZ", nil)
		reqBadPct.URL.RawPath = "/api/owners/amazon%ZZ"
		reqBadPct = withTargetParam(reqBadPct, "amazon%ZZ")
		recBadPct := httptest.NewRecorder()
		h.Clear(recBadPct, reqBadPct)
		assert.Equal(t, http.StatusBadRequest, recBadPct.Code)
	})

	t.Run("returns sanitized 500 on persistence failure", func(t *testing.T) {
		badOwnersPath := filepath.Join(t.TempDir(), "owners.json")
		svc, err := owners.NewService(&config.Config{}, badOwnersPath, nil)
		require.NoError(t, err)
		h := NewOwnersHandler(svc, nil, true)

		req := withTargetParam(httptest.NewRequest(http.MethodDelete, "/api/owners/walmart", nil), "walmart")
		rec := httptest.NewRecorder()
		h.Clear(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), badOwnersPath)
	})
}
