package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
		chatCalls        atomic.Int32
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
			_, _ = w.Write([]byte(`{"data":{"is_free_tier":true}}`))
		case "/chat/completions":
			if r.Header.Get("Authorization") != "Bearer "+mintedAPIKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			chatCalls.Add(1)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"categorizations\":[{\"item_name\":\"Organic Milk\",\"category_id\":\"cat-1\",\"category_name\":\"Groceries\",\"confidence\":0.95}]}"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(oauthStub.Close)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	monarchStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(body, []byte("allTransactions")) {
			_, _ = fmt.Fprintf(w, `{"data":{"allTransactions":{"totalCount":1,"results":[{"id":"tx-auth-1","amount":-18.00,"date":%q,"merchant":{"id":"m-costco","name":"Costco"}}]}}}`, today.Format("2006-01-02"))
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
	syncSvc := service.NewSyncService(
		appCfg,
		nil,
		storage.NewMockRepository(),
		logger,
		map[string]service.ProviderFactory{
			"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				return &integrationProvider{
					orders: []providers.Order{
						integrationOrder{
							id:    "CST-AUTH-1",
							date:  today,
							total: 18.00,
							items: []providers.OrderItem{
								integrationOrderItem{name: "Organic Milk", price: 18.00},
							},
						},
					},
				}, nil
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
		logger,
		api.WithMonarchProvider(func() (*monarch.Client, error) { return monarchClient, nil }),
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
	sync1, err := httpClient.Post(ts.URL+"/api/sync", "application/json", strings.NewReader(`{"provider":"costco","dry_run":true}`))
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

	// 5. POST /api/sync -> 202 and categorizes the order via the newly stored OpenRouter backend without restart.
	sync2, err := httpClient.Post(ts.URL+"/api/sync", "application/json", strings.NewReader(`{"provider":"costco","dry_run":true}`))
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
	assert.Equal(t, int32(1), chatCalls.Load(), "sync job must execute its categorizer against oauthStub with the newly minted OpenRouter key")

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

	sync3, err := httpClient.Post(ts.URL+"/api/sync", "application/json", strings.NewReader(`{"provider":"costco","dry_run":true}`))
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
	srv := api.NewServer(cfg, storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))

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

	// Cross-site Sec-Fetch-Site is rejected with 403 on DELETE and PUT as well.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodDelete, "/api/auth/openrouter"},
		{http.MethodPut, "/api/auth/status"},
	} {
		reqFS, rErr := http.NewRequest(tc.method, baseURL+tc.path, nil)
		require.NoError(t, rErr)
		reqFS.Header.Set("Sec-Fetch-Site", "cross-site")
		respFS, dErr := client.Do(reqFS)
		require.NoError(t, dErr)
		_ = respFS.Body.Close()
		assert.Equal(t, http.StatusForbidden, respFS.StatusCode, "%s %s cross-site", tc.method, tc.path)
	}

	// Non-loopback bind (0.0.0.0) always rejects /api/auth/* with 403 even with valid BearerToken or AllowInsecureRemote.
	remoteCfg := api.Config{
		Host:        "0.0.0.0",
		Port:        8080,
		BearerToken: testAPIToken,
	}
	remoteSrv := api.NewServer(remoteCfg, storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	remoteReq := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
	remoteReq.Host = "127.0.0.1:8080"
	remoteReq.RemoteAddr = "127.0.0.1:54321"
	remoteReq.Header.Set("Authorization", "Bearer "+testAPIToken)
	assert.Equal(t, http.StatusForbidden, serveRouter(remoteSrv, remoteReq).Code)

	insecureRemoteSrv := api.NewServer(api.Config{Host: "0.0.0.0", Port: 8080, AllowInsecureRemote: true}, storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))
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
	srv := api.NewServer(api.DefaultConfig(), storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))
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
		{http.MethodPost, "/api/auth/api-key"},
		{http.MethodPut, "/api/auth/active"},
		{http.MethodGet, "/api/auth/flows/chatgpt-123"},
	} {
		var got string
		credStore, _ := newTestFileStore(t)
		authService := authsvc.NewService(credStore, slog.New(slog.DiscardHandler))
		cfg := api.DefaultConfig()
		cfg.OnFirstAPIRequest = func(group string) { got = group }
		srv := api.NewServer(cfg, storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler), api.WithAuthService(authService))
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Host = "127.0.0.1:8080"
		req.RemoteAddr = "127.0.0.1:54321"
		if tc.method == http.MethodPost || tc.method == http.MethodPut {
			req.Header.Set("Content-Type", "application/json")
		}
		_ = serveRouter(srv, req)
		assert.Equal(t, "auth", got, "%s %s", tc.method, tc.path)
	}
}

func TestAuthIntegration_APIKeyEntryAndActiveSwitching(t *testing.T) {
	testenv.Isolate(t)

	const (
		openAIKey     = "sk-proj-integration-openai-999999"
		anthropicKey  = "sk-ant-integration-claude-888888"
		geminiKey     = "AIzaSyIntegrationGeminiKey777777"
		openRouterKey = "sk-or-v1-integration-manual-666666"
		invalidKey    = "sk-proj-integration-rejected-000000"
	)

	var openAIHits, anthropicHits, geminiHits, openRouterHits atomic.Int32

	openAIStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openAIHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer "+openAIKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1-mini"}]}`))
	}))
	t.Cleanup(openAIStub.Close)

	anthropicStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropicHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/models" || r.Header.Get("x-api-key") != anthropicKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-5"}]}`))
	}))
	t.Cleanup(anthropicStub.Close)

	geminiStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		geminiHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer "+geminiKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"API key not valid"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gemini-2.5-flash"}]}`))
	}))
	t.Cleanup(geminiStub.Close)

	openRouterStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openRouterHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/key" || r.Header.Get("Authorization") != "Bearer "+openRouterKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid credentials"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"is_free_tier":false}}`))
	}))
	t.Cleanup(openRouterStub.Close)

	stubURLs := map[string]string{
		credentials.ProviderOpenAI:     openAIStub.URL,
		credentials.ProviderAnthropic:  anthropicStub.URL,
		credentials.ProviderGemini:     geminiStub.URL,
		credentials.ProviderOpenRouter: openRouterStub.URL,
	}

	var logBuf syncSafeLogBuf
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	credStore, _ := newTestFileStore(t)
	authService := authsvc.NewService(credStore, logger)

	// Pre-seed an OAuth OpenRouter record and an expired ChatGPT OAuth record.
	require.NoError(t, credStore.Set(t.Context(), credentials.Record{
		Provider:    credentials.ProviderOpenRouter,
		Kind:        credentials.KindOAuthPKCE,
		AccessToken: "sk-or-oauth-old-secret-111111",
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}))
	require.NoError(t, credStore.Set(t.Context(), credentials.Record{
		Provider:    credentials.ProviderChatGPT,
		Kind:        credentials.KindOAuthPKCE,
		AccessToken: "tok-expired-chatgpt-secret-222222",
		ExpiresAt:   time.Now().UTC().Add(-time.Minute),
	}))

	appCfg := &config.Config{}
	apiCfg := api.DefaultConfig()
	apiCfg.Port = 0
	srv := api.NewServer(
		apiCfg,
		storage.NewMockRepository(),
		nil,
		logger,
		api.WithAppConfig(appCfg),
		api.WithAuthService(authService),
		api.WithAuthDeps(api.AuthDeps{
			ValidateRecord: func(ctx context.Context, rec credentials.Record) error {
				stubRec := rec
				stubRec.BaseURL = stubURLs[rec.Provider]
				res, err := clients.ResolveRecordBackend(stubRec, logger)
				if err != nil {
					return err
				}
				return res.Backend.HealthCheck(ctx)
			},
		}),
	)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		ts.Close()
	})
	httpClient := ts.Client()

	var allBodies []string
	doJSON := func(t *testing.T, method, path, body string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		allBodies = append(allBodies, string(b))
		return resp, b
	}

	// 1. Invalid key rejected with 422 before persisting.
	badResp, badBody := doJSON(t, http.MethodPost, "/api/auth/api-key", fmt.Sprintf(`{"provider":"openai","api_key":%q}`, invalidKey))
	require.Equal(t, http.StatusUnprocessableEntity, badResp.StatusCode)
	var badErr dto.APIError
	require.NoError(t, json.Unmarshal(badBody, &badErr))
	assert.Equal(t, dto.ErrCodeValidation, badErr.Code)

	// 2. Save keys for all four cloud providers through real ResolveRecordBackend + HealthCheck stubs.
	for _, tc := range []struct {
		provider string
		key      string
		model    string
	}{
		{credentials.ProviderOpenAI, openAIKey, "gpt-4.1-mini"},
		{credentials.ProviderAnthropic, anthropicKey, "claude-sonnet-4-5"},
		{credentials.ProviderGemini, geminiKey, "gemini-2.5-flash"},
		{credentials.ProviderOpenRouter, openRouterKey, "openai/gpt-4.1-mini"},
	} {
		resp, body := doJSON(t, http.MethodPost, "/api/auth/api-key", fmt.Sprintf(`{"provider":%q,"api_key":%q,"model":%q}`, tc.provider, tc.key, tc.model))
		require.Equal(t, http.StatusOK, resp.StatusCode, "provider=%s body=%s", tc.provider, string(body))
		var out dto.SaveAPIKeyResponse
		require.NoError(t, json.Unmarshal(body, &out))
		assert.Equal(t, tc.provider, out.Credential.Provider)
		assert.Equal(t, credentials.KindAPIKey, out.Credential.Kind)
		assert.True(t, out.Credential.HasSecret)
		assert.Equal(t, tc.model, out.Credential.Model)
		assert.Equal(t, tc.provider, out.EffectiveBackend.Provider)
		assert.Equal(t, clients.CredentialSourceAuthStore, out.EffectiveBackend.PrecedenceSource)
		assert.Empty(t, out.ShadowWarning)
	}
	assert.GreaterOrEqual(t, openAIHits.Load(), int32(2))
	assert.Equal(t, int32(1), anthropicHits.Load())
	assert.Equal(t, int32(1), geminiHits.Load())
	assert.Equal(t, int32(1), openRouterHits.Load())

	// Confirm manual OpenRouter replaced OAuth record cleanly as KindAPIKey.
	orRec, err := credStore.Get(t.Context(), credentials.ProviderOpenRouter)
	require.NoError(t, err)
	assert.Equal(t, credentials.KindAPIKey, orRec.Kind)
	assert.Equal(t, openRouterKey, orRec.APIKey)
	assert.Empty(t, orRec.AccessToken)

	// 3. Switching to expired ChatGPT OAuth returns 422 without mutating active_provider.
	expResp, _ := doJSON(t, http.MethodPut, "/api/auth/active", `{"provider":"chatgpt"}`)
	require.Equal(t, http.StatusUnprocessableEntity, expResp.StatusCode)
	activeBefore, err := credStore.GetActive(t.Context())
	require.NoError(t, err)
	assert.Equal(t, credentials.ProviderOpenRouter, activeBefore)

	// 4. Switch active provider to anthropic and update model via PUT /api/auth/active.
	swResp, swBody := doJSON(t, http.MethodPut, "/api/auth/active", `{"provider":"anthropic","model":"claude-haiku-4-5"}`)
	require.Equal(t, http.StatusOK, swResp.StatusCode)
	var swOut dto.SetActiveAuthResponse
	require.NoError(t, json.Unmarshal(swBody, &swOut))
	assert.Equal(t, credentials.ProviderAnthropic, swOut.ActiveProvider)
	assert.Equal(t, "claude-haiku-4-5", swOut.Credential.Model)
	assert.Equal(t, credentials.ProviderAnthropic, swOut.EffectiveBackend.Provider)
	assert.Equal(t, "claude-haiku-4-5", swOut.EffectiveBackend.Model)
	assert.Equal(t, clients.CredentialSourceAuthStore, swOut.EffectiveBackend.PrecedenceSource)

	// Confirm ResolveBackendWithStore resolves the newly active provider and model without re-authenticating.
	resolved, err := clients.ResolveBackendWithStore(appCfg, credStore, logger)
	require.NoError(t, err)
	assert.Equal(t, credentials.ProviderAnthropic, resolved.Backend.Info().Provider)
	assert.Equal(t, "claude-haiku-4-5", resolved.Backend.Info().Model)
	assert.Equal(t, clients.CredentialSourceAuthStore, resolved.Source)

	// 5. Env shadowing: switch succeeds (200), effective_backend stays env, shadow_warning explains why.
	t.Setenv("OPENAI_API_KEY", "sk-env-shadow-e2e-555555")
	shResp, shBody := doJSON(t, http.MethodPut, "/api/auth/active", `{"provider":"gemini"}`)
	require.Equal(t, http.StatusOK, shResp.StatusCode)
	var shOut dto.SetActiveAuthResponse
	require.NoError(t, json.Unmarshal(shBody, &shOut))
	assert.Equal(t, credentials.ProviderGemini, shOut.ActiveProvider)
	assert.Equal(t, "gemini-2.5-flash", shOut.Credential.Model, "omitted model must preserve stored model")
	assert.Equal(t, clients.CredentialSourceEnv, shOut.EffectiveBackend.PrecedenceSource)
	assert.Contains(t, shOut.ShadowWarning, "OPENAI_API_KEY")

	// 6. Verify no secret ever appeared in any HTTP response body or captured slog output.
	secrets := []string{openAIKey, anthropicKey, geminiKey, openRouterKey, invalidKey, "sk-env-shadow-e2e-555555"}
	logs := logBuf.String()
	for _, secret := range secrets {
		assert.NotContains(t, logs, secret, "slog output leaked secret")
		for _, body := range allBodies {
			assert.NotContains(t, body, secret, "HTTP response body leaked secret")
		}
	}
}

func TestAuthIntegration_NonLoopbackBearerPrecedenceOnAPIKeyAndActive(t *testing.T) {
	testenv.Isolate(t)

	const token = "integration-bearer-token-0123456789"
	credStore, _ := newTestFileStore(t)
	require.NoError(t, credStore.SetActiveRecord(t.Context(), credentials.Record{
		Provider: credentials.ProviderOpenAI,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-existing-open",
	}))
	require.NoError(t, credStore.Set(t.Context(), credentials.Record{
		Provider: credentials.ProviderAnthropic,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-existing-ant",
	}))

	authService := authsvc.NewService(credStore, slog.New(slog.DiscardHandler))
	cfg := api.DefaultConfig()
	cfg.Host = "0.0.0.0"
	cfg.BearerToken = token
	srv := api.NewServer(
		cfg,
		storage.NewMockRepository(),
		nil,
		slog.New(slog.DiscardHandler),
		api.WithAuthService(authService),
		api.WithAuthDeps(api.AuthDeps{
			ValidateRecord: func(context.Context, credentials.Record) error { return nil },
		}),
	)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/auth/api-key", `{"provider":"gemini","api_key":"AIzaSyBlockedKey1234567890"}`},
		{http.MethodPut, "/api/auth/active", `{"provider":"anthropic"}`},
	} {
		// Missing token -> 401 unauthorized.
		reqNoTok := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		reqNoTok.Host = "127.0.0.1:8080"
		reqNoTok.RemoteAddr = "127.0.0.1:54321"
		reqNoTok.Header.Set("Content-Type", "application/json")
		rec401 := serveRouter(srv, reqNoTok)
		require.Equal(t, http.StatusUnauthorized, rec401.Code, "%s %s without token", tc.method, tc.path)

		// Invalid token -> 401 unauthorized.
		reqBadTok := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		reqBadTok.Host = "127.0.0.1:8080"
		reqBadTok.RemoteAddr = "127.0.0.1:54321"
		reqBadTok.Header.Set("Content-Type", "application/json")
		reqBadTok.Header.Set("Authorization", "Bearer wrong-token-000000000000")
		recBad401 := serveRouter(srv, reqBadTok)
		require.Equal(t, http.StatusUnauthorized, recBad401.Code, "%s %s with bad token", tc.method, tc.path)

		// Valid token on non-loopback bind -> 403 forbidden from AuthLoopback without mutating store.
		reqValidTok := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		reqValidTok.Host = "127.0.0.1:8080"
		reqValidTok.RemoteAddr = "127.0.0.1:54321"
		reqValidTok.Header.Set("Content-Type", "application/json")
		reqValidTok.Header.Set("Authorization", "Bearer "+token)
		rec403 := serveRouter(srv, reqValidTok)
		require.Equal(t, http.StatusForbidden, rec403.Code, "%s %s with valid token on 0.0.0.0", tc.method, tc.path)
	}

	// Confirm credentials.Store was never mutated.
	_, err := credStore.Get(t.Context(), credentials.ProviderGemini)
	assert.ErrorIs(t, err, credentials.ErrNotFound)
	active, err := credStore.GetActive(t.Context())
	require.NoError(t, err)
	assert.Equal(t, credentials.ProviderOpenAI, active)
}
