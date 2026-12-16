package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/localprobe"
	openrouterclient "github.com/eshaffer321/itemize/internal/adapters/clients/openrouter"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/api/dto"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

type syncSafeLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncSafeLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncSafeLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type noopWalmartProvider struct{}

func (noopWalmartProvider) Name() string        { return "walmart" }
func (noopWalmartProvider) DisplayName() string { return "Walmart" }
func (noopWalmartProvider) FetchOrders(context.Context, providers.FetchOptions) (providers.FetchResult, error) {
	return providers.FetchResult{}, nil
}
func (noopWalmartProvider) GetOrderDetails(context.Context, string) (providers.Order, error) {
	return nil, nil
}
func (noopWalmartProvider) SupportsDeliveryTips() bool        { return false }
func (noopWalmartProvider) SupportsRefunds() bool             { return false }
func (noopWalmartProvider) SupportsBulkFetch() bool           { return true }
func (noopWalmartProvider) GetRateLimit() time.Duration       { return 0 }
func (noopWalmartProvider) HealthCheck(context.Context) error { return nil }

func newTestFileStore(t *testing.T) (credentials.Store, string) {
	t.Helper()
	credPath := filepath.Join(t.TempDir(), "credentials.json")
	store := credentials.NewStore(credentials.StoreOptions{
		FilePath:        credPath,
		DisableKeychain: true,
		ForceFile:       true,
		GOOS:            "linux",
	})
	return store, credPath
}

func TestAuthIntegration_EndToEndBootAuthSyncDisconnectAndRedaction(t *testing.T) {
	testenv.Isolate(t)

	const (
		mintedAPIKey  = "sk-or-v1-minted-e2e-secret-9876543210"
		monarchCookie = "session_id=monarch-e2e-cookie-secret; csrftoken=csrf-secret"
	)
	t.Setenv("MONARCH_COOKIE", monarchCookie)

	var (
		capturedVerifier string
		verifierMu       sync.Mutex
		keyChecks        atomic.Int32
	)
	oauthStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/auth/keys":
			var body struct {
				Code         string `json:"code"`
				CodeVerifier string `json:"code_verifier"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Code == "" || body.CodeVerifier == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			verifierMu.Lock()
			capturedVerifier = body.CodeVerifier
			verifierMu.Unlock()
			_, _ = w.Write([]byte(`{"key":"` + mintedAPIKey + `"}`))
		case "/key":
			if r.Header.Get("Authorization") != "Bearer "+mintedAPIKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			keyChecks.Add(1)
			_, _ = w.Write([]byte(`{"data":{"is_free_tier":true}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(oauthStub.Close)

	monarchStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(body, []byte("allTransactions")) {
			_, _ = w.Write([]byte(`{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"categories":[{"id":"cat-1","name":"Groceries","isDisabled":false,"group":{"id":"g-1","name":"Food","type":"expense"}}]}}`))
	}))
	t.Cleanup(monarchStub.Close)

	monarchClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: monarchStub.URL,
		Cookie:  monarchCookie,
	})
	require.NoError(t, err)

	var logBuf syncSafeLogBuf
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	credStore, credPath := newTestFileStore(t)
	authService := authsvc.NewService(credStore, logger)
	authService.RegisterProvider(openrouterclient.NewAuthProvider(openrouterclient.AuthOptions{
		AuthBaseURL: oauthStub.URL + "/authorize",
		APIBaseURL:  oauthStub.URL,
		HTTPClient:  oauthStub.Client(),
		Logger:      logger,
	}))

	appCfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: filepath.Join(t.TempDir(), "sync.db")},
	}
	var resolvedProviderMu sync.Mutex
	var resolvedProvider string
	var resolvedSource string
	syncSvc := service.NewSyncService(
		appCfg,
		nil,
		storage.NewMockRepository(),
		logger,
		map[string]service.ProviderFactory{
			"walmart": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				return noopWalmartProvider{}, nil
			},
		},
		service.WithClientFactory(func() (*clients.Clients, error) {
			c, cErr := clients.NewClientsWithOptions(appCfg, clients.ClientOptions{
				Store:  credStore,
				Logger: logger,
			})
			if cErr != nil {
				return nil, cErr
			}
			// Verify the newly stored backend is active and accepts the minted key against oauthStub.
			res, rErr := clients.ResolveBackendWithStore(appCfg, credStore, logger)
			if rErr != nil {
				return nil, rErr
			}
			if hErr := res.Backend.HealthCheck(context.Background()); hErr != nil {
				return nil, hErr
			}
			resolvedProviderMu.Lock()
			resolvedProvider = res.Backend.Info().Provider
			resolvedSource = res.Source
			resolvedProviderMu.Unlock()
			c.Monarch = monarchClient
			return c, nil
		}),
	)

	var openBrowserCalls atomic.Int32
	apiCfg := api.DefaultConfig()
	apiCfg.Port = 0
	srv := api.NewServer(
		apiCfg,
		storage.NewMockRepository(),
		syncSvc,
		monarchClient,
		logger,
		api.WithAppConfig(appCfg),
		api.WithAuthService(authService),
		api.WithAuthDeps(api.AuthDeps{
			OpenBrowser: func(context.Context, string) error {
				openBrowserCalls.Add(1)
				return nil
			},
		}),
	)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		ts.Close()
	})
	httpClient := ts.Client()

	var allHTTPBodies []string
	recordBody := func(t *testing.T, resp *http.Response) []byte {
		t.Helper()
		defer resp.Body.Close()
		b, readErr := io.ReadAll(resp.Body)
		require.NoError(t, readErr)
		allHTTPBodies = append(allHTTPBodies, string(b))
		return b
	}

	// 1. Boot with zero AI credentials -> configured: false, precedence_source: "none".
	stResp, err := httpClient.Get(ts.URL + "/api/auth/status")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, stResp.StatusCode)
	var st dto.AuthStatusResponse
	require.NoError(t, json.Unmarshal(recordBody(t, stResp), &st))
	assert.False(t, st.EffectiveBackend.Configured)
	assert.Equal(t, "none", st.EffectiveBackend.PrecedenceSource)
	assert.Empty(t, st.Credentials)

	// 2. POST /api/sync -> 503 not_configured.
	sync1, err := httpClient.Post(ts.URL+"/api/sync", "application/json", strings.NewReader(`{"provider":"walmart","dry_run":true}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, sync1.StatusCode)
	var syncErr dto.APIError
	require.NoError(t, json.Unmarshal(recordBody(t, sync1), &syncErr))
	assert.Equal(t, dto.ErrCodeNotConfigured, syncErr.Code)

	// 3. POST /api/auth/openrouter/start (open_browser omitted -> false) -> 202.
	startResp, err := httpClient.Post(ts.URL+"/api/auth/openrouter/start", "application/json", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, startResp.StatusCode)
	var started dto.StartAuthResponse
	require.NoError(t, json.Unmarshal(recordBody(t, startResp), &started))
	assert.Equal(t, "openrouter", started.Provider)
	assert.Equal(t, "pending", started.Status)
	assert.False(t, started.BrowserOpened)
	assert.Zero(t, openBrowserCalls.Load())
	assert.Contains(t, started.RedirectURI, "http://127.0.0.1:")
	assert.Contains(t, started.RedirectURI, "/callback/")

	// Complete the OAuth callback AFTER POST /start has fully returned (catches request-context kill-switch).
	parsedAuth, err := url.Parse(started.AuthURL)
	require.NoError(t, err)
	cbURL, err := url.Parse(parsedAuth.Query().Get("callback_url"))
	require.NoError(t, err)
	cbQ := cbURL.Query()
	cbQ.Set("code", "auth-code-e2e")
	cbURL.RawQuery = cbQ.Encode()

	cbResp, err := httpClient.Get(cbURL.String())
	require.NoError(t, err)
	_ = cbResp.Body.Close()
	require.Equal(t, http.StatusOK, cbResp.StatusCode)

	// Poll until completed with redacted credential and empty auth_url.
	var completed dto.AuthFlowResponse
	require.Eventually(t, func() bool {
		pollResp, pErr := httpClient.Get(ts.URL + "/api/auth/flows/" + started.FlowID)
		if pErr != nil {
			return false
		}
		b := recordBody(t, pollResp)
		var f dto.AuthFlowResponse
		if pollResp.StatusCode == http.StatusOK && json.Unmarshal(b, &f) == nil && f.Status == "completed" {
			completed = f
			return true
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
	assert.Empty(t, completed.AuthURL)
	assert.Empty(t, completed.RedirectURI)
	require.NotNil(t, completed.Credential)
	assert.Equal(t, credentials.ProviderOpenRouter, completed.Credential.Provider)
	assert.True(t, completed.Credential.HasSecret)

	// 4. GET /api/auth/status -> configured: true, precedence_source: "auth_store".
	stResp2, err := httpClient.Get(ts.URL + "/api/auth/status")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, stResp2.StatusCode)
	require.NoError(t, json.Unmarshal(recordBody(t, stResp2), &st))
	assert.True(t, st.EffectiveBackend.Configured)
	assert.Equal(t, clients.CredentialSourceAuthStore, st.EffectiveBackend.PrecedenceSource)
	assert.Equal(t, "openrouter", st.EffectiveBackend.Provider)

	// 5. POST /api/sync -> 202 and executes using newly stored backend without restart.
	checksBeforeSync := keyChecks.Load()
	sync2, err := httpClient.Post(ts.URL+"/api/sync", "application/json", strings.NewReader(`{"provider":"walmart","dry_run":true}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, sync2.StatusCode)
	var startSync dto.StartSyncResponse
	require.NoError(t, json.Unmarshal(recordBody(t, sync2), &startSync))

	require.Eventually(t, func() bool {
		r, gErr := httpClient.Get(ts.URL + "/api/sync/" + startSync.JobID)
		if gErr != nil {
			return false
		}
		defer r.Body.Close()
		var job dto.SyncJobResponse
		return r.StatusCode == http.StatusOK && json.NewDecoder(r.Body).Decode(&job) == nil && job.Status == "completed"
	}, 5*time.Second, 20*time.Millisecond)
	resolvedProviderMu.Lock()
	assert.Equal(t, "openrouter", resolvedProvider)
	assert.Equal(t, clients.CredentialSourceAuthStore, resolvedSource)
	resolvedProviderMu.Unlock()
	assert.Greater(t, keyChecks.Load(), checksBeforeSync, "sync must have resolved the newly stored OpenRouter API key")

	// 6. DELETE /api/auth/openrouter -> 200; second DELETE -> 404; POST /api/sync -> 503 again.
	del1Req, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/auth/openrouter", nil)
	require.NoError(t, err)
	del1, err := httpClient.Do(del1Req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, del1.StatusCode)
	_ = recordBody(t, del1)

	del2Req, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/auth/openrouter", nil)
	require.NoError(t, err)
	del2, err := httpClient.Do(del2Req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, del2.StatusCode)
	_ = recordBody(t, del2)

	sync3, err := httpClient.Post(ts.URL+"/api/sync", "application/json", strings.NewReader(`{"provider":"walmart","dry_run":true}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, sync3.StatusCode)
	require.NoError(t, json.Unmarshal(recordBody(t, sync3), &syncErr))
	assert.Equal(t, dto.ErrCodeNotConfigured, syncErr.Code)

	// Redaction audit across slog JSON and all HTTP responses.
	verifierMu.Lock()
	verifier := capturedVerifier
	verifierMu.Unlock()
	require.NotEmpty(t, verifier)

	logs := logBuf.String()
	for _, forbidden := range []string{mintedAPIKey, monarchCookie, "monarch-e2e-cookie-secret", verifier, started.AuthURL} {
		assert.NotContains(t, logs, forbidden, "slog leaked secret")
	}
	joinedHTTP := strings.Join(allHTTPBodies, "\n")
	for _, forbidden := range []string{mintedAPIKey, monarchCookie, "monarch-e2e-cookie-secret", verifier, credPath, "store_path", `"state":`} {
		assert.NotContains(t, joinedHTTP, forbidden, "HTTP response leaked secret or forbidden field")
	}
}

func TestAuthIntegration_RealTCPLoopbackDNSRebindingAndShutdown(t *testing.T) {
	testenv.Isolate(t)

	credStore, _ := newTestFileStore(t)
	authService := authsvc.NewService(credStore, slog.New(slog.DiscardHandler))
	authService.RegisterProvider(openrouterclient.NewAuthProvider(openrouterclient.AuthOptions{
		AuthBaseURL: "https://openrouter.example/auth",
	}))

	cfg := api.DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.AllowedOrigins = []string{"http://localhost:5173"}
	srv := api.NewServer(cfg, storage.NewMockRepository(), nil, nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))

	startErrCh := make(chan error, 1)
	go func() { startErrCh <- srv.Start() }()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		<-startErrCh
	})

	require.Eventually(t, func() bool { return srv.BoundAddr() != "" }, 2*time.Second, 10*time.Millisecond)
	boundAddr := srv.BoundAddr()
	_, port, err := net.SplitHostPort(boundAddr)
	require.NoError(t, err)
	baseURL := "http://" + boundAddr
	client := &http.Client{Timeout: 2 * time.Second}

	// Canonical same-origin request succeeds.
	reqOK, err := http.NewRequest(http.MethodGet, baseURL+"/api/auth/status", nil)
	require.NoError(t, err)
	reqOK.Header.Set("Origin", baseURL)
	respOK, err := client.Do(reqOK)
	require.NoError(t, err)
	_ = respOK.Body.Close()
	assert.Equal(t, http.StatusOK, respOK.StatusCode)

	// DNS-rebinding Host header returns 403.
	reqRebind, err := http.NewRequest(http.MethodGet, baseURL+"/api/auth/status", nil)
	require.NoError(t, err)
	reqRebind.Host = "evil.example:" + port
	respRebind, err := client.Do(reqRebind)
	require.NoError(t, err)
	_ = respRebind.Body.Close()
	assert.Equal(t, http.StatusForbidden, respRebind.StatusCode)

	// Cross-site, empty, duplicate, and unbound loopback alias Origins all return 403 on GET and HEAD.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, tc := range []struct {
			name      string
			origins   []string
			fetchSite []string
		}{
			{"disallowed origin", []string{"https://evil.example"}, nil},
			{"unbound alias origin", []string{"http://localhost:" + port}, nil},
			{"empty origin", []string{""}, nil},
			{"duplicate origin", []string{baseURL, baseURL}, nil},
			{"cross-site fetch metadata", nil, []string{"cross-site"}},
			{"same-site fetch metadata", nil, []string{"same-site"}},
			{"duplicate fetch metadata", nil, []string{"same-origin", "none"}},
		} {
			req, rErr := http.NewRequest(method, baseURL+"/api/auth/status", nil)
			require.NoError(t, rErr)
			for _, o := range tc.origins {
				req.Header.Add("Origin", o)
			}
			for _, fs := range tc.fetchSite {
				req.Header.Add("Sec-Fetch-Site", fs)
			}
			resp, dErr := client.Do(req)
			require.NoError(t, dErr)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusForbidden, resp.StatusCode, "%s %s", method, tc.name)
		}
	}

	// Allowlisted Origin is admitted on GET /api/auth/status.
	reqAllow, err := http.NewRequest(http.MethodGet, baseURL+"/api/auth/status", nil)
	require.NoError(t, err)
	reqAllow.Header.Set("Origin", "http://localhost:5173")
	respAllow, err := client.Do(reqAllow)
	require.NoError(t, err)
	_ = respAllow.Body.Close()
	assert.Equal(t, http.StatusOK, respAllow.StatusCode)
	assert.Equal(t, "http://localhost:5173", respAllow.Header.Get("Access-Control-Allow-Origin"))

	// Mismatched Referer on POST when Origin is absent returns 403.
	reqRef, err := http.NewRequest(http.MethodPost, baseURL+"/api/auth/openrouter/start", nil)
	require.NoError(t, err)
	reqRef.Header.Set("Content-Type", "application/json")
	reqRef.Header.Set("Referer", "https://evil.example/phish")
	respRef, err := client.Do(reqRef)
	require.NoError(t, err)
	_ = respRef.Body.Close()
	assert.Equal(t, http.StatusForbidden, respRef.StatusCode)

	// Non-loopback bind (0.0.0.0) always rejects /api/auth/* with 403 even with valid BearerToken or AllowInsecureRemote.
	remoteCfg := api.Config{
		Host:        "0.0.0.0",
		Port:        8080,
		BearerToken: testAPIToken,
	}
	remoteSrv := api.NewServer(remoteCfg, storage.NewMockRepository(), nil, nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	remoteReq := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
	remoteReq.Host = "127.0.0.1:8080"
	remoteReq.RemoteAddr = "127.0.0.1:54321"
	remoteReq.Header.Set("Authorization", "Bearer "+testAPIToken)
	assert.Equal(t, http.StatusForbidden, serveRouter(remoteSrv, remoteReq).Code)

	insecureRemoteSrv := api.NewServer(api.Config{Host: "0.0.0.0", Port: 8080, AllowInsecureRemote: true}, storage.NewMockRepository(), nil, nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))
	t.Cleanup(func() { _ = insecureRemoteSrv.Shutdown(context.Background()) })
	insecureReq := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
	insecureReq.Host = "127.0.0.1:8080"
	insecureReq.RemoteAddr = "127.0.0.1:54321"
	assert.Equal(t, http.StatusForbidden, serveRouter(insecureRemoteSrv, insecureReq).Code)

	// Start an in-flight OAuth flow, verify callback listener is open, then shut down server and confirm dial fails.
	startResp, err := client.Post(baseURL+"/api/auth/openrouter/start", "application/json", nil)
	require.NoError(t, err)
	defer startResp.Body.Close()
	require.Equal(t, http.StatusAccepted, startResp.StatusCode)
	var started dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(startResp.Body).Decode(&started))

	cbParsed, err := url.Parse(started.RedirectURI)
	require.NoError(t, err)
	conn, err := net.DialTimeout("tcp", cbParsed.Host, time.Second)
	require.NoError(t, err)
	_ = conn.Close()

	require.NoError(t, srv.Shutdown(context.Background()))

	connAfter, err := net.DialTimeout("tcp", cbParsed.Host, 250*time.Millisecond)
	if connAfter != nil {
		_ = connAfter.Close()
	}
	require.Error(t, err, "Server.Shutdown must close in-flight OAuth callback listener immediately")
	assert.ErrorIs(t, err, syscall.ECONNREFUSED)
}

func TestAuthIntegration_LocalSelectEnvShadowingAndHostIDSurvival(t *testing.T) {
	testenv.Isolate(t)

	authDir := filepath.Join(t.TempDir(), "auth")
	t.Setenv(credentials.EnvAuthDir, authDir)
	hostIDPath := filepath.Join(authDir, "chatgpt-host.json")
	hostID, err := credentials.LoadOrCreateHostID(hostIDPath)
	require.NoError(t, err)

	// Export OPENAI_API_KEY so saving Ollama stays shadowed by env precedence.
	t.Setenv("OPENAI_API_KEY", "sk-env-shadow-1234567890")

	credStore, _ := newTestFileStore(t)
	authService := authsvc.NewService(credStore, slog.New(slog.DiscardHandler))
	require.NoError(t, authService.SaveActiveRecord(t.Context(), credentials.Record{
		Provider:    credentials.ProviderChatGPT,
		Kind:        credentials.KindOAuthPKCE,
		AccessToken: "at-chatgpt-secret",
	}))

	srv := api.NewServer(
		api.DefaultConfig(),
		storage.NewMockRepository(),
		nil,
		nil,
		slog.New(slog.DiscardHandler),
		api.WithAppConfig(&config.Config{}),
		api.WithAuthService(authService),
		api.WithAuthDeps(api.AuthDeps{
			ProbeLocal: func(_ context.Context, spec localprobe.EndpointSpec, _ localprobe.Options) localprobe.Server {
				return localprobe.Server{
					Kind:              spec.Kind,
					Name:              spec.Name,
					BaseURL:           spec.BaseURL,
					Reachable:         true,
					Models:            []string{"llama3.2:latest"},
					CapabilitiesKnown: true,
				}
			},
		}),
	)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		ts.Close()
	})
	client := ts.Client()

	// POST /api/auth/local/select saves ollama while effective_backend reports env shadowing.
	selResp, err := client.Post(ts.URL+"/api/auth/local/select", "application/json", strings.NewReader(`{"provider":"ollama","base_url":"http://127.0.0.1:11434/v1","model":"llama3.2"}`))
	require.NoError(t, err)
	defer selResp.Body.Close()
	require.Equal(t, http.StatusOK, selResp.StatusCode)
	var sel dto.SelectLocalResponse
	require.NoError(t, json.NewDecoder(selResp.Body).Decode(&sel))
	assert.Equal(t, credentials.ProviderOllama, sel.Credential.Provider)
	assert.True(t, sel.EffectiveBackend.Configured)
	assert.Equal(t, clients.CredentialSourceEnv, sel.EffectiveBackend.PrecedenceSource)
	assert.Equal(t, "openai", sel.EffectiveBackend.Provider)

	// GET /api/auth/status contains saved ollama record.
	stResp, err := client.Get(ts.URL + "/api/auth/status")
	require.NoError(t, err)
	defer stResp.Body.Close()
	var st dto.AuthStatusResponse
	require.NoError(t, json.NewDecoder(stResp.Body).Decode(&st))
	var foundOllama bool
	for _, c := range st.Credentials {
		if c.Provider == credentials.ProviderOllama && c.Model == "llama3.2" {
			foundOllama = true
		}
	}
	assert.True(t, foundOllama, "saved ollama record should appear in status credentials")

	// DELETE /api/auth/chatgpt preserves chatgpt-host.json.
	delReq, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/auth/chatgpt", nil)
	require.NoError(t, err)
	delResp, err := client.Do(delReq)
	require.NoError(t, err)
	_ = delResp.Body.Close()
	require.Equal(t, http.StatusOK, delResp.StatusCode)

	_, statErr := os.Stat(hostIDPath)
	require.NoError(t, statErr, "chatgpt-host.json must survive DELETE /api/auth/chatgpt")
	afterID, err := credentials.LoadOrCreateHostID(hostIDPath)
	require.NoError(t, err)
	assert.Equal(t, hostID, afterID)
}

func TestAuthIntegration_ConcurrentCancelVsCallbackRace(t *testing.T) {
	testenv.Isolate(t)

	oauthStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/auth/keys":
			_, _ = w.Write([]byte(`{"key":"sk-or-v1-race-key-1234567890"}`))
		case "/key":
			_, _ = w.Write([]byte(`{"data":{"is_free_tier":true}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(oauthStub.Close)

	credStore, _ := newTestFileStore(t)
	authService := authsvc.NewService(credStore, slog.New(slog.DiscardHandler))
	authService.RegisterProvider(openrouterclient.NewAuthProvider(openrouterclient.AuthOptions{
		AuthBaseURL: oauthStub.URL + "/authorize",
		APIBaseURL:  oauthStub.URL,
		HTTPClient:  oauthStub.Client(),
	}))
	srv := api.NewServer(api.DefaultConfig(), storage.NewMockRepository(), nil, nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		ts.Close()
	})
	client := ts.Client()

	for range 5 {
		startResp, err := client.Post(ts.URL+"/api/auth/openrouter/start", "application/json", nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, startResp.StatusCode)
		var started dto.StartAuthResponse
		require.NoError(t, json.NewDecoder(startResp.Body).Decode(&started))
		_ = startResp.Body.Close()

		parsed, err := url.Parse(started.AuthURL)
		require.NoError(t, err)
		cbURL := parsed.Query().Get("callback_url") + "&code=race-code"

		gate := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var delCode atomic.Int32
		go func() {
			defer wg.Done()
			<-gate
			req, rErr := http.NewRequest(http.MethodDelete, ts.URL+"/api/auth/flows/"+started.FlowID, nil)
			if rErr != nil {
				return
			}
			resp, dErr := client.Do(req)
			if dErr == nil {
				delCode.Store(int32(resp.StatusCode))
				_ = resp.Body.Close()
			}
		}()
		go func() {
			defer wg.Done()
			<-gate
			resp, gErr := client.Get(cbURL)
			if gErr == nil {
				_ = resp.Body.Close()
			}
		}()
		close(gate)
		wg.Wait()

		// DELETE must succeed (200) or lose the commit-boundary race (409), never 500,
		// and its HTTP outcome must match the flow's terminal state.
		code := int(delCode.Load())
		require.True(t, code == http.StatusOK || code == http.StatusConflict, "unexpected cancel status %d", code)

		var final dto.AuthFlowResponse
		require.Eventually(t, func() bool {
			resp, gErr := client.Get(ts.URL + "/api/auth/flows/" + started.FlowID)
			if gErr != nil {
				return false
			}
			defer resp.Body.Close()
			return resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&final) == nil &&
				(final.Status == "completed" || final.Status == "cancelled" || final.Status == "failed")
		}, 5*time.Second, 15*time.Millisecond)
		assert.Empty(t, final.AuthURL)
		if code == http.StatusOK {
			assert.Equal(t, "cancelled", final.Status)
		} else {
			assert.Equal(t, "completed", final.Status)
		}
	}
}

func TestAuthIntegration_TelemetryRouteGroup(t *testing.T) {
	testenv.Isolate(t)

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/auth/chatgpt/start"},
		{http.MethodGet, "/api/auth/flows/chatgpt-123"},
	} {
		var got string
		credStore, _ := newTestFileStore(t)
		authService := authsvc.NewService(credStore, slog.New(slog.DiscardHandler))
		cfg := api.DefaultConfig()
		cfg.OnFirstAPIRequest = func(group string) { got = group }
		srv := api.NewServer(cfg, storage.NewMockRepository(), nil, nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Host = "127.0.0.1:8080"
		req.RemoteAddr = "127.0.0.1:54321"
		if tc.method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		_ = serveRouter(srv, req)
		assert.Equal(t, "auth", got, "%s %s", tc.method, tc.path)
	}
}
