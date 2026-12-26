package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
)

type writeDeadlineRecorder struct {
	*httptest.ResponseRecorder
	writeDeadline time.Time
	setCalls      int
	setErr        error
}

func (r *writeDeadlineRecorder) SetWriteDeadline(t time.Time) error {
	r.setCalls++
	if r.setErr != nil {
		return r.setErr
	}
	r.writeDeadline = t
	return nil
}

func TestDoctorHandler_Get(t *testing.T) {
	t.Run("returns 503 when doctor deps are unconfigured", func(t *testing.T) {
		h := NewDoctorHandler(&config.Config{}, nil, nil)
		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/doctor", nil))

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
	})

	t.Run("rejects invalid offline, providers/exclude filters, and timeout with 400", func(t *testing.T) {
		deps := doctor.Deps{}
		h := NewDoctorHandler(&config.Config{}, &deps, nil)

		for _, query := range []string{
			"?offline=maybe",
			"?providers=unknownstore",
			"?exclude=walmart:acct",
			"?timeout=0",
			"?timeout=-5s",
			"?timeout=-2",
			"?timeout=notaduration",
			"?timeout=NaN",
			"?timeout=Inf",
		} {
			rec := httptest.NewRecorder()
			h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/doctor"+query, nil))
			assert.Equal(t, http.StatusBadRequest, rec.Code, "query=%s", query)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
		}
	})

	t.Run("defaults to offline=true and 10s timeout without extending write deadline", func(t *testing.T) {
		var sawOffline bool
		deps := doctor.Deps{
			CheckStorage: func(_ context.Context, _ *config.Config) (doctor.StorageStatus, error) {
				return doctor.StorageStatus{DatabasePath: "monarch_sync.db", CachedItems: 4, CacheEnabled: true}, nil
			},
			CheckMonarch: func(_ context.Context, _ *config.Config, offline bool) (doctor.MonarchStatus, error) {
				sawOffline = offline
				return doctor.MonarchStatus{CredentialSource: clients.CredentialSourceEnv}, nil
			},
			CheckLLM: func(_ context.Context, _ *config.Config, offline bool) (doctor.LLMStatus, error) {
				assert.True(t, offline)
				return doctor.LLMStatus{Provider: "openai", Model: "gpt-6-luna"}, nil
			},
			Discover: func(_ *config.Config) (targets.Discovery, error) {
				return targets.Discovery{}, nil
			},
		}

		h := NewDoctorHandler(nil, &deps, nil)
		rec := &writeDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/doctor?providers=storage,monarch,categorizer", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, sawOffline)
		assert.Equal(t, 0, rec.setCalls, "offline doctor should not override write deadline")

		var resp dto.DoctorResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.True(t, resp.Offline)
		assert.Equal(t, "10s", resp.Timeout)
		assert.True(t, resp.Healthy)
		assert.Equal(t, dto.DoctorSummaryResponse{OK: 3}, resp.Summary)
		require.Len(t, resp.Checks, 3)
	})

	t.Run("online mode extends per-request write deadline, clamps timeout, and returns 200 even on check failure", func(t *testing.T) {
		deps := doctor.Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, offline bool) (doctor.MonarchStatus, error) {
				assert.False(t, offline)
				return doctor.MonarchStatus{}, errors.New("session expired")
			},
		}
		h := NewDoctorHandler(&config.Config{}, &deps, nil)

		for _, tc := range []struct {
			query       string
			wantTimeout string
		}{
			{"?offline=false&providers=monarch&timeout=500ms", "1s"},
			{"?offline=false&providers=monarch&timeout=0.2", "1s"},
			{"?offline=false&providers=monarch&timeout=5", "5s"},
			{"?offline=false&providers=monarch&timeout=60s", "15s"},
			{"?offline=false&providers=monarch&timeout=1e20", "15s"},
		} {
			rec := &writeDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			before := time.Now()
			h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/doctor"+tc.query, nil))

			require.Equal(t, http.StatusOK, rec.Code, tc.query)
			assert.Equal(t, 1, rec.setCalls, tc.query)
			assert.True(t, rec.writeDeadline.After(before.Add(doctorWriteGrace)), tc.query)

			var resp dto.DoctorResponse
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
			assert.False(t, resp.Offline)
			assert.Equal(t, tc.wantTimeout, resp.Timeout)
			assert.False(t, resp.Healthy)
			assert.Equal(t, 1, resp.Summary.Failed)
		}
	})

	t.Run("returns 500 when doctor.Run fails during discovery or SetWriteDeadline fails", func(t *testing.T) {
		depsErr := doctor.Deps{
			Discover: func(_ *config.Config) (targets.Discovery, error) {
				return targets.Discovery{}, errors.New("disk error")
			},
		}
		h := NewDoctorHandler(&config.Config{}, &depsErr, nil)
		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/doctor", nil))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)

		depsOK := doctor.Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (doctor.MonarchStatus, error) {
				return doctor.MonarchStatus{}, nil
			},
		}
		h2 := NewDoctorHandler(&config.Config{}, &depsOK, nil)
		badRec := &writeDeadlineRecorder{
			ResponseRecorder: httptest.NewRecorder(),
			setErr:           errors.New("conn closed"),
		}
		h2.Get(badRec, httptest.NewRequest(http.MethodGet, "/api/doctor?offline=false&providers=monarch", nil))
		assert.Equal(t, http.StatusInternalServerError, badRec.Code)
	})

	t.Run("redacts secrets and home-directory paths from doctor JSON output", func(t *testing.T) {
		fakeHome := filepath.Join(t.TempDir(), "secret-user-home")
		t.Setenv("HOME", fakeHome)
		t.Setenv("USERPROFILE", fakeHome)

		dbPath := filepath.Join(fakeHome, "private", "monarch_sync.db")
		credFile := filepath.Join(fakeHome, ".itemize", "credentials.json")
		amzCookie := filepath.Join(fakeHome, ".amazon-go", "custom-cookies.json")

		cfg := &config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
			Providers: config.ProvidersConfig{
				Amazon: config.AmazonConfig{CookieFile: amzCookie},
			},
		}
		deps := doctor.Deps{
			CheckStorage: func(_ context.Context, _ *config.Config) (doctor.StorageStatus, error) {
				return doctor.StorageStatus{DatabasePath: dbPath, CachedItems: 2, CacheEnabled: true}, nil
			},
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (doctor.MonarchStatus, error) {
				return doctor.MonarchStatus{
					CredentialSource:       clients.CredentialSourceAuthStore,
					CredentialStoreBackend: credentials.BackendFile,
					CredentialStorePath:    credFile,
					FixHint:                "cookie session_id=supersecretcookie123; csrftoken=csrfsecret456",
				}, errors.New("rejected session_id=supersecretcookie123 and Authorization: Bearer bearer_secret_789")
			},
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (doctor.LLMStatus, error) {
				return doctor.LLMStatus{
					FixHint: "bad key sk-proj-secretkey123456789 and refresh_token=rt_secret_token_999",
				}, errors.New("invalid api key sk-ant-api03-secretkey123456 at " + credFile)
			},
			Discover: func(_ *config.Config) (targets.Discovery, error) {
				return targets.Discovery{
					AmazonAccountHas: func(string) (bool, string) {
						return false, amzCookie + " not found"
					},
				}, nil
			},
		}

		h := NewDoctorHandler(cfg, &deps, nil)
		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/doctor", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.DoctorResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.NotEmpty(t, resp.Checks)

		wantDBPath := "~/" + filepath.Join("private", "monarch_sync.db")
		wantAmzPath := "~/" + filepath.Join(".amazon-go", "custom-cookies.json")
		var sawDBPath, sawAmzPath bool
		for _, c := range resp.Checks {
			for _, field := range []string{c.Detail, c.Fix} {
				for _, forbidden := range []string{
					fakeHome,
					"supersecretcookie123",
					"csrfsecret456",
					"bearer_secret_789",
					"sk-proj-secretkey123456789",
					"sk-ant-api03-secretkey123456",
					"rt_secret_token_999",
				} {
					assert.NotContains(t, field, forbidden, "doctor check %q leaked %q", c.Key, forbidden)
				}
			}
			if c.Key == targets.CoreStorage && strings.Contains(c.Detail, wantDBPath) {
				sawDBPath = true
			}
			if c.Key == targets.ProviderAmazon && strings.Contains(c.Detail, wantAmzPath) {
				sawAmzPath = true
			}
		}
		assert.True(t, sawDBPath, "expected decoded storage detail to contain %q", wantDBPath)
		assert.True(t, sawAmzPath, "expected decoded amazon detail to contain %q", wantAmzPath)
	})

	t.Run("redacts spaced username in configured path under another user's home", func(t *testing.T) {
		fakeHome := filepath.Join(t.TempDir(), "operator")
		t.Setenv("HOME", fakeHome)
		t.Setenv("USERPROFILE", fakeHome)

		otherPath := "/Users/Alice Smith/monarch_sync.db"
		cfg := &config.Config{
			Storage: config.StorageConfig{DatabasePath: otherPath},
		}
		deps := doctor.Deps{
			CheckStorage: func(_ context.Context, _ *config.Config) (doctor.StorageStatus, error) {
				return doctor.StorageStatus{DatabasePath: otherPath, CachedItems: 1, CacheEnabled: true}, nil
			},
		}

		h := NewDoctorHandler(cfg, &deps, nil)
		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/doctor?providers=storage", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.DoctorResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.Len(t, resp.Checks, 1)
		assert.NotContains(t, resp.Checks[0].Detail, "Alice")
		assert.NotContains(t, resp.Checks[0].Detail, "Smith")
		assert.Contains(t, resp.Checks[0].Detail, "~/monarch_sync.db")
	})

	t.Run("effectiveCfg overrides stale static cfg so online diagnostics reflect live owner updates", func(t *testing.T) {
		staleCfg := &config.Config{
			Providers: config.ProvidersConfig{
				Walmart: config.WalmartConfig{Owner: "TypoName"},
			},
		}
		liveCfg := &config.Config{
			Providers: config.ProvidersConfig{
				Walmart: config.WalmartConfig{Owner: "Shared"},
			},
		}
		var sawOwner string
		deps := doctor.Deps{
			CheckMonarch: func(_ context.Context, c *config.Config, _ bool) (doctor.MonarchStatus, error) {
				sawOwner = c.ResolveTargetOwner("walmart", "", false)
				return doctor.MonarchStatus{CredentialSource: clients.CredentialSourceEnv}, nil
			},
		}

		h := NewDoctorHandler(staleCfg, &deps, func() *config.Config { return liveCfg })
		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/doctor?providers=monarch", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "Shared", sawOwner)
	})

	t.Run("wire enum constants match doctor package status and group values", func(t *testing.T) {
		assert.Equal(t, dto.DoctorCheckStatus(doctor.StatusOK), dto.DoctorCheckStatusOK)
		assert.Equal(t, dto.DoctorCheckStatus(doctor.StatusWarn), dto.DoctorCheckStatusWarn)
		assert.Equal(t, dto.DoctorCheckStatus(doctor.StatusSkip), dto.DoctorCheckStatusSkip)
		assert.Equal(t, dto.DoctorCheckStatus(doctor.StatusFail), dto.DoctorCheckStatusFail)
		assert.Equal(t, dto.DoctorCheckGroup(doctor.GroupCore), dto.DoctorCheckGroupCore)
		assert.Equal(t, dto.DoctorCheckGroup(doctor.GroupProviders), dto.DoctorCheckGroupProviders)
	})
}
