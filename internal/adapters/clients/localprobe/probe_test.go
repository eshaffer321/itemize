package localprobe

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscover_ParsesOllamaAndLMStudioInDeterministicOrderConcurrently(t *testing.T) {
	var bothStarted sync.WaitGroup
	bothStarted.Add(2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	go func() {
		bothStarted.Wait()
		releaseOnce.Do(func() { close(release) })
	}()

	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/tags", r.URL.Path)
		bothStarted.Done()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"models": [
				{"name": "llama3.2:latest", "model": "llama3.2:latest"},
				{"name": "", "model": "qwen2.5:7b"},
				{"name": "llama3.2:latest", "model": "llama3.2:latest"},
				{"name": "  ", "model": "  "},
				{"name": "mistral:latest"}
			]
		}`))
	}))
	defer ollamaSrv.Close()

	lmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v1/models", r.URL.Path)
		bothStarted.Done()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object": "list",
			"data": [
				{"id": "meta-llama-3.1-8b-instruct", "object": "model", "owned_by": "local"},
				{"id": "  "},
				{"id": "meta-llama-3.1-8b-instruct", "object": "model", "owned_by": "local"},
				{"id": "qwen2.5-coder-7b"}
			]
		}`))
	}))
	defer lmSrv.Close()

	got := Discover(context.Background(), Options{
		Timeout: 2 * time.Second,
		Endpoints: []EndpointSpec{
			{
				Kind:     KindOllama,
				Name:     "Ollama",
				ProbeURL: ollamaSrv.URL + "/api/tags",
				BaseURL:  ollamaSrv.URL + "/v1",
			},
			{
				Kind:     KindLMStudio,
				Name:     "LM Studio",
				ProbeURL: lmSrv.URL + "/v1/models",
				BaseURL:  lmSrv.URL + "/v1",
			},
		},
	})

	require.Len(t, got, 2)

	assert.Equal(t, KindOllama, got[0].Kind)
	assert.Equal(t, "Ollama", got[0].Name)
	assert.True(t, got[0].Reachable)
	assert.NoError(t, got[0].Err)
	assert.Equal(t, []string{"llama3.2:latest", "qwen2.5:7b", "mistral:latest"}, got[0].Models)

	assert.Equal(t, KindLMStudio, got[1].Kind)
	assert.Equal(t, "LM Studio", got[1].Name)
	assert.True(t, got[1].Reachable)
	assert.NoError(t, got[1].Err)
	assert.Equal(t, []string{"meta-llama-3.1-8b-instruct", "qwen2.5-coder-7b"}, got[1].Models)
}

func TestProbeEndpoint_EmptyModelLists(t *testing.T) {
	tests := []struct {
		name string
		kind Kind
		body string
	}{
		{name: "ollama empty array", kind: KindOllama, body: `{"models":[]}`},
		{name: "ollama null", kind: KindOllama, body: `{"models":null}`},
		{name: "lmstudio empty array", kind: KindLMStudio, body: `{"object":"list","data":[]}`},
		{name: "lmstudio null", kind: KindLMStudio, body: `{"object":"list","data":null}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			res := ProbeEndpoint(context.Background(), EndpointSpec{
				Kind:     tc.kind,
				ProbeURL: srv.URL,
				BaseURL:  srv.URL + "/v1",
			}, Options{})

			assert.True(t, res.Reachable)
			assert.NoError(t, res.Err)
			assert.Empty(t, res.Models)
		})
	}
}

func TestProbeEndpoint_InvalidResponsesAndErrors(t *testing.T) {
	t.Run("missing expected JSON key marks unreachable", func(t *testing.T) {
		ollamaOther := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}))
		defer ollamaOther.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: ollamaOther.URL,
		}, Options{})
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "missing models field")

		lmOther := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}))
		defer lmOther.Close()

		resLM := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindLMStudio,
			ProbeURL: lmOther.URL,
		}, Options{})
		assert.False(t, resLM.Reachable)
		assert.ErrorContains(t, resLM.Err, "missing data field")
	})

	t.Run("invalid JSON and wrong field types", func(t *testing.T) {
		badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`not-json`))
		}))
		defer badJSON.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{Kind: KindOllama, ProbeURL: badJSON.URL}, Options{})
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "invalid JSON")

		badOllamaModels := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"models":"nope"}`))
		}))
		defer badOllamaModels.Close()
		resBadOllama := ProbeEndpoint(context.Background(), EndpointSpec{Kind: KindOllama, ProbeURL: badOllamaModels.URL}, Options{})
		assert.False(t, resBadOllama.Reachable)
		assert.ErrorContains(t, resBadOllama.Err, "invalid Ollama models field")

		badLMData := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":"nope"}`))
		}))
		defer badLMData.Close()
		resBadLM := ProbeEndpoint(context.Background(), EndpointSpec{Kind: KindLMStudio, ProbeURL: badLMData.URL}, Options{})
		assert.False(t, resBadLM.Reachable)
		assert.ErrorContains(t, resBadLM.Err, "invalid LM Studio data field")
	})

	t.Run("non-200 status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{Kind: KindOllama, ProbeURL: srv.URL}, Options{})
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "unexpected HTTP status 503")
	})

	t.Run("connection refused", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedURL := srv.URL
		srv.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: closedURL + "/api/tags",
		}, Options{})
		assert.False(t, res.Reachable)
		assert.Error(t, res.Err)
	})

	t.Run("timeout exceeding 150ms default", func(t *testing.T) {
		var capturedBudget time.Duration
		var hasDeadline bool
		fakeClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var deadline time.Time
				deadline, hasDeadline = r.Context().Deadline()
				if hasDeadline {
					capturedBudget = time.Until(deadline)
				}
				return nil, context.DeadlineExceeded
			}),
		}
		budgetRes := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: "http://127.0.0.1:11434/api/tags",
		}, Options{HTTPClient: fakeClient})
		assert.False(t, budgetRes.Reachable)
		assert.True(t, hasDeadline)
		assert.Greater(t, capturedBudget, time.Duration(0))
		assert.LessOrEqual(t, capturedBudget, 150*time.Millisecond)

		received := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(received)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}))
		defer slow.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: slow.URL + "/api/tags",
		}, Options{})

		select {
		case <-received:
		default:
			t.Fatal("expected slow probe server to receive request before timeout")
		}
		assert.False(t, res.Reachable)
		require.Error(t, res.Err)
		assert.True(t, errors.Is(res.Err, context.DeadlineExceeded) || strings.Contains(res.Err.Error(), "Client.Timeout"),
			"expected deadline exceeded or client timeout error, got: %v", res.Err)
	})

	t.Run("redirect refusal", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			_, _ = w.Write([]byte(`{"models":[{"name":"llama3.2:latest"}]}`))
		}))
		defer target.Close()

		redirLoopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/api/tags", http.StatusFound)
		}))
		defer redirLoopback.Close()

		resLoop := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: redirLoopback.URL,
		}, Options{})
		assert.False(t, resLoop.Reachable)
		assert.ErrorContains(t, resLoop.Err, "redirects are not allowed")
		assert.Zero(t, targetHits.Load())

		redirExternal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com/api/tags", http.StatusFound)
		}))
		defer redirExternal.Close()

		resExt := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: redirExternal.URL,
		}, Options{})
		assert.False(t, resExt.Reachable)
		assert.ErrorContains(t, resExt.Err, "redirects are not allowed")
	})

	t.Run("response body over 1 MiB limit", func(t *testing.T) {
		huge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"models":[{"name":"` + strings.Repeat("a", maxProbeBodyBytes+128) + `"}]}`))
		}))
		defer huge.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: huge.URL,
		}, Options{Timeout: time.Second})
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "1 MiB")
	})

	t.Run("unsupported kind", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"models":[]}`))
		}))
		defer srv.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     Kind("unknown"),
			ProbeURL: srv.URL,
		}, Options{})
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "unsupported local server kind")
	})
}

func TestProbeEndpoint_NonLoopbackRejectedBeforeDial(t *testing.T) {
	tests := []struct {
		name     string
		probeURL string
		baseURL  string
	}{
		{name: "remote domain", probeURL: "http://example.com:11434/api/tags"},
		{name: "private LAN IP", probeURL: "http://192.168.1.50:11434/api/tags"},
		{name: "bad scheme", probeURL: "ftp://localhost:11434/api/tags"},
		{name: "userinfo in probe URL", probeURL: "http://user:pass@localhost:11434/api/tags"},
		{name: "empty probe URL", probeURL: ""},
		{name: "non-loopback baseURL", probeURL: "http://localhost:11434/api/tags", baseURL: "http://10.0.0.5:11434/v1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var dialed atomic.Bool
			client := &http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					dialed.Store(true)
					return nil, nil
				}),
			}
			res := ProbeEndpoint(context.Background(), EndpointSpec{
				Kind:     KindOllama,
				ProbeURL: tc.probeURL,
				BaseURL:  tc.baseURL,
			}, Options{HTTPClient: client})
			assert.False(t, res.Reachable)
			assert.Error(t, res.Err)
			assert.False(t, dialed.Load(), "must reject non-loopback target before dialing")
		})
	}
}

func TestProbeEndpoint_DialTimeLoopbackEnforcement(t *testing.T) {
	nonLoopbackLookup := func(_ context.Context, _ string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	}

	t.Run("default transport rejects localhost resolving to non-loopback IP before dialing", func(t *testing.T) {
		var dialed atomic.Bool
		tr := &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				dialed.Store(true)
				return nil, errors.New("unexpected dial")
			},
		}
		res := probeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: "http://localhost:11434/api/tags",
		}, Options{HTTPClient: &http.Client{Transport: tr}}, nonLoopbackLookup)
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "non-loopback")
		assert.False(t, dialed.Load())
	})

	t.Run("custom DialTLSContext rejects https localhost resolving to non-loopback IP before dialing", func(t *testing.T) {
		var tlsDialed atomic.Bool
		tr := &http.Transport{
			DialTLSContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				tlsDialed.Store(true)
				return nil, errors.New("unexpected TLS dial")
			},
		}
		res := probeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: "https://localhost:11434/api/tags",
		}, Options{HTTPClient: &http.Client{Transport: tr}}, nonLoopbackLookup)
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "non-loopback")
		assert.False(t, tlsDialed.Load())
	})

	t.Run("deprecated DialTLS rejects https localhost resolving to non-loopback IP before dialing", func(t *testing.T) {
		var tlsDialed atomic.Bool
		tr := &http.Transport{
			DialTLS: func(_, _ string) (net.Conn, error) {
				tlsDialed.Store(true)
				return nil, errors.New("unexpected legacy TLS dial")
			},
		}
		res := probeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: "https://localhost:11434/api/tags",
		}, Options{HTTPClient: &http.Client{Transport: tr}}, nonLoopbackLookup)
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "non-loopback")
		assert.False(t, tlsDialed.Load())
	})

	t.Run("nil transport ignores mutated http.DefaultTransport TLS dialer and rejects non-loopback lookup", func(t *testing.T) {
		origDefault := http.DefaultTransport
		var tlsDialed atomic.Bool
		http.DefaultTransport = &http.Transport{
			DialTLSContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				tlsDialed.Store(true)
				return nil, errors.New("unexpected default transport TLS dial")
			},
		}
		defer func() { http.DefaultTransport = origDefault }()

		res := probeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: "https://localhost:11434/api/tags",
		}, Options{}, nonLoopbackLookup)
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "non-loopback")
		assert.False(t, tlsDialed.Load())
	})

	t.Run("custom RoundTripper rejects localhost resolving to non-loopback IP before sending request", func(t *testing.T) {
		var sent atomic.Bool
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				sent.Store(true)
				return nil, errors.New("unexpected request")
			}),
		}
		res := probeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: "http://localhost:11434/api/tags",
		}, Options{HTTPClient: client}, nonLoopbackLookup)
		assert.False(t, res.Reachable)
		assert.ErrorContains(t, res.Err, "non-loopback")
		assert.False(t, sent.Load())
	})

	t.Run("resolveLoopbackIPs and loopbackDialControl reject invalid and non-loopback inputs", func(t *testing.T) {
		_, err := resolveLoopbackIPs(context.Background(), "", nil)
		assert.ErrorContains(t, err, "empty dial host")

		_, err = resolveLoopbackIPs(context.Background(), "192.168.1.50", nil)
		assert.ErrorContains(t, err, "non-loopback dial address")

		ips, err := resolveLoopbackIPs(context.Background(), "127.0.0.1", nil)
		require.NoError(t, err)
		assert.Equal(t, []net.IP{net.ParseIP("127.0.0.1")}, ips)

		_, err = resolveLoopbackIPs(context.Background(), "localhost", func(context.Context, string) ([]net.IPAddr, error) {
			return nil, errors.New("dns failure")
		})
		assert.ErrorContains(t, err, "dns failure")

		_, err = resolveLoopbackIPs(context.Background(), "localhost", func(context.Context, string) ([]net.IPAddr, error) {
			return nil, nil
		})
		assert.ErrorContains(t, err, "no IP addresses resolved")

		require.NoError(t, loopbackDialControl("tcp", "127.0.0.1:11434", nil))
		assert.ErrorContains(t, loopbackDialControl("tcp", "192.168.1.1:11434", nil), "non-loopback")
		assert.ErrorContains(t, loopbackDialControl("tcp", "bad-addr", nil), "invalid dial address")
	})
}

func TestHelpers_DetectKind_EndpointSpec_HasModel(t *testing.T) {
	kind, ok := DetectKindFromBaseURL("http://localhost:11434/v1")
	assert.True(t, ok)
	assert.Equal(t, KindOllama, kind)

	kind, ok = DetectKindFromBaseURL("http://127.0.0.1:1234/v1")
	assert.True(t, ok)
	assert.Equal(t, KindLMStudio, kind)

	_, ok = DetectKindFromBaseURL("http://192.168.1.10:11434/v1")
	assert.False(t, ok)

	_, ok = DetectKindFromBaseURL("http://localhost:8080/v1")
	assert.False(t, ok)

	ollamaSpec, ok := EndpointSpecForBaseURL(KindOllama, "http://127.0.0.1:54321/v1/")
	require.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:54321/api/tags", ollamaSpec.ProbeURL)
	assert.Equal(t, "http://127.0.0.1:54321/v1", ollamaSpec.BaseURL)

	lmSpec, ok := EndpointSpecForBaseURL(KindLMStudio, "http://localhost:1234/v1")
	require.True(t, ok)
	assert.Equal(t, "http://localhost:1234/v1/models", lmSpec.ProbeURL)
	assert.Equal(t, "http://localhost:1234/v1", lmSpec.BaseURL)

	encodedLM, ok := EndpointSpecForBaseURL(KindLMStudio, "http://localhost:1234/tenant%2Fa/v1")
	require.True(t, ok)
	assert.Equal(t, "http://localhost:1234/tenant%2Fa/v1/models", encodedLM.ProbeURL)
	assert.Equal(t, "http://localhost:1234/tenant%2Fa/v1", encodedLM.BaseURL)

	encodedOllama, ok := EndpointSpecForBaseURL(KindOllama, "http://localhost:11434/tenant%2Fa/v1")
	require.True(t, ok)
	assert.Equal(t, "http://localhost:11434/tenant%2Fa/api/tags", encodedOllama.ProbeURL)
	assert.Equal(t, "http://localhost:11434/tenant%2Fa/v1", encodedOllama.BaseURL)

	// Unauthenticated probe URLs strip query parameters (e.g. ?token=secret) while keeping escaped paths.
	encodedLMQuery, ok := EndpointSpecForBaseURL(KindLMStudio, "http://localhost:1234/tenant%2Fa/v1?token=secret")
	require.True(t, ok)
	assert.Equal(t, "http://localhost:1234/tenant%2Fa/v1/models", encodedLMQuery.ProbeURL)
	assert.Equal(t, "http://localhost:1234/tenant%2Fa/v1", encodedLMQuery.BaseURL)

	_, ok = EndpointSpecForBaseURL(Kind("other"), "http://localhost:1234/v1")
	assert.False(t, ok)

	assert.True(t, HasModel(KindOllama, []string{"llama3.2:latest", "qwen2.5:7b"}, "llama3.2"))
	assert.True(t, HasModel(KindOllama, []string{"llama3.2:latest"}, "llama3.2:latest"))
	assert.False(t, HasModel(KindOllama, []string{"llama3.2:latest"}, "llama3.2:1b"))
	assert.False(t, HasModel(KindLMStudio, []string{"llama3.2:latest"}, "llama3.2"))
	assert.True(t, HasModel(KindLMStudio, []string{"meta-llama-3.1-8b-instruct"}, "meta-llama-3.1-8b-instruct"))
	assert.False(t, HasModel(KindOllama, []string{"llama3.2:latest"}, "  "))

	defaults := DefaultEndpoints()
	require.Len(t, defaults, 2)
	assert.Equal(t, KindOllama, defaults[0].Kind)
	assert.Equal(t, DefaultOllamaProbeURL, defaults[0].ProbeURL)
	assert.Equal(t, DefaultOllamaBaseURL, defaults[0].BaseURL)
	assert.Equal(t, KindLMStudio, defaults[1].Kind)
	assert.Equal(t, DefaultLMStudioProbeURL, defaults[1].ProbeURL)
	assert.Equal(t, DefaultLMStudioBaseURL, defaults[1].BaseURL)
}

func TestProbeEndpoint_OllamaCapabilitiesSelectsChatModel(t *testing.T) {
	t.Run("prefers first completion-capable model over non-chat models", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{
				"models": [
					{"name": "laya:latest", "capabilities": ["decision"]},
					{"name": "nomic-embed-text:latest", "capabilities": ["embedding"]},
					{"name": "llama3.2:3b", "capabilities": ["completion", "tools"]}
				]
			}`))
		}))
		defer srv.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: srv.URL + "/api/tags",
			BaseURL:  srv.URL + "/v1",
		}, Options{})
		assert.True(t, res.Reachable)
		assert.NoError(t, res.Err)
		assert.Equal(t, []string{"laya:latest", "nomic-embed-text:latest", "llama3.2:3b"}, res.Models)
		assert.Equal(t, []string{"laya:latest", "nomic-embed-text:latest"}, res.NonCompletionModels)
		assert.Equal(t, []string{"llama3.2:3b"}, res.SelectableModels())
		assert.True(t, res.IsKnownNonCompletionModel("laya:latest"))
		assert.True(t, res.IsKnownNonCompletionModel("nomic-embed-text"))
		assert.False(t, res.IsKnownNonCompletionModel("llama3.2:3b"))
		assert.Equal(t, "llama3.2:3b", res.RecommendedModel)
		assert.True(t, res.CapabilitiesKnown)
	})

	t.Run("returns empty RecommendedModel when all models explicitly lack completion capability", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{
				"models": [
					{"name": "nomic-embed-text:latest", "capabilities": ["embedding"]}
				]
			}`))
		}))
		defer srv.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: srv.URL + "/api/tags",
			BaseURL:  srv.URL + "/v1",
		}, Options{})
		assert.True(t, res.Reachable)
		assert.NoError(t, res.Err)
		assert.Equal(t, []string{"nomic-embed-text:latest"}, res.Models)
		assert.Equal(t, []string{"nomic-embed-text:latest"}, res.NonCompletionModels)
		assert.Empty(t, res.SelectableModels())
		assert.True(t, res.IsKnownNonCompletionModel("nomic-embed-text:latest"))
		assert.Equal(t, "", res.RecommendedModel)
		assert.True(t, res.CapabilitiesKnown)
	})

	t.Run("prefers explicit completion model over earlier entry with omitted capabilities", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{
				"models": [
					{"name": "nomic-embed-text:latest"},
					{"name": "llama3.2:3b", "capabilities": ["completion"]}
				]
			}`))
		}))
		defer srv.Close()

		res := ProbeEndpoint(context.Background(), EndpointSpec{
			Kind:     KindOllama,
			ProbeURL: srv.URL + "/api/tags",
			BaseURL:  srv.URL + "/v1",
		}, Options{})
		assert.True(t, res.Reachable)
		assert.NoError(t, res.Err)
		assert.Empty(t, res.NonCompletionModels)
		assert.Equal(t, []string{"nomic-embed-text:latest", "llama3.2:3b"}, res.SelectableModels())
		assert.False(t, res.IsKnownNonCompletionModel("nomic-embed-text:latest"))
		assert.Equal(t, []string{"nomic-embed-text:latest"}, res.UnknownCapabilityModels)
		assert.False(t, res.HasModelCapabilities("nomic-embed-text:latest"))
		assert.False(t, res.HasModelCapabilities("nomic-embed-text"))
		assert.True(t, res.HasModelCapabilities("llama3.2:3b"))
		assert.Equal(t, "llama3.2:3b", res.RecommendedModel)
		assert.True(t, res.CapabilitiesKnown)

		// CheckCompletionModel skips probe for models with known completion capability,
		// and probes when an individual model's capabilities are missing even if
		// CapabilitiesKnown is true for the server.
		var probed []string
		probeFn := func(_ context.Context, _, model string, _ Options) ([]string, bool) {
			probed = append(probed, model)
			return []string{"embedding"}, true
		}
		ok, viaProbe := res.CheckCompletionModel(context.Background(), KindOllama, "http://127.0.0.1:11434/v1", "llama3.2:3b", Options{}, probeFn)
		assert.True(t, ok)
		assert.False(t, viaProbe)
		assert.Empty(t, probed)

		ok, viaProbe = res.CheckCompletionModel(context.Background(), KindOllama, "http://127.0.0.1:11434/v1", "nomic-embed-text", Options{}, probeFn)
		assert.False(t, ok)
		assert.True(t, viaProbe)
		assert.Equal(t, []string{"nomic-embed-text"}, probed)

		// NewLoopbackHTTPClient configures a finite IdleConnTimeout for per-job reuse safety.
		lbClient := NewLoopbackHTTPClient(5 * time.Second)
		lbTransport, isTr := lbClient.Transport.(*http.Transport)
		require.True(t, isTr)
		assert.Greater(t, lbTransport.IdleConnTimeout, time.Duration(0))
	})

	t.Run("unknown capabilities keep all models selectable", func(t *testing.T) {
		srv := Server{
			Kind:   KindLMStudio,
			Models: []string{"qwen2.5-7b"},
		}
		assert.Equal(t, []string{"qwen2.5-7b"}, srv.SelectableModels())
		assert.False(t, srv.IsKnownNonCompletionModel("qwen2.5-7b"))
	})

	t.Run("ProbeOllamaModelCapabilities queries POST /api/show and handles missing capabilities", func(t *testing.T) {
		var body atomic.Value
		body.Store(`{"capabilities":["embedding"]}`)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/api/show" {
				_, _ = w.Write([]byte(body.Load().(string)))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		caps, ok := ProbeOllamaModelCapabilities(context.Background(), srv.URL+"/v1", "nomic-embed-text:latest", Options{})
		require.True(t, ok)
		assert.Equal(t, []string{"embedding"}, caps)

		body.Store(`{"capabilities":["Completion","Tools"]}`)
		caps, ok = ProbeOllamaModelCapabilities(context.Background(), srv.URL+"/v1", "llama3.2:latest", Options{})
		require.True(t, ok)
		assert.Equal(t, []string{"completion", "tools"}, caps)

		body.Store(`{"modelfile":"FROM llama3.2"}`)
		caps, ok = ProbeOllamaModelCapabilities(context.Background(), srv.URL+"/v1", "llama3.2:latest", Options{})
		assert.False(t, ok)
		assert.Nil(t, caps)

		caps, ok = ProbeOllamaModelCapabilities(context.Background(), "https://example.com/v1", "llama3.2:latest", Options{})
		assert.False(t, ok)
		assert.Nil(t, caps)
	})
}

func TestValidateLoopbackURL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "valid localhost http", raw: "http://localhost:11434/v1"},
		{name: "valid loopback ipv4 https", raw: "https://127.0.0.1:8080/v1"},
		{name: "empty url", raw: "   ", wantErr: "empty URL"},
		{name: "non-http scheme", raw: "ftp://localhost:11434/v1", wantErr: "must be an http:// or https:// URL with a host"},
		{name: "userinfo rejected", raw: "http://user:pass@localhost:11434/v1", wantErr: "must not include userinfo credentials"},
		{name: "non-loopback host rejected", raw: "https://api.example.com/v1", wantErr: "refusing non-loopback host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLoopbackURL(tc.raw, "local URL")
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestParseOpenAIModels(t *testing.T) {
	t.Run("trims blanks and deduplicates preserving order", func(t *testing.T) {
		got, err := ParseOpenAIModels([]byte(`{"object":"list","data":[{"id":" qwen2.5:latest "},{"id":"  "},{"id":"llama3.2"},{"id":"qwen2.5:latest"}]}`))
		require.NoError(t, err)
		assert.Equal(t, []string{"qwen2.5:latest", "llama3.2"}, got)
	})

	t.Run("handles null data array", func(t *testing.T) {
		got, err := ParseOpenAIModels([]byte(`{"data":null}`))
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("errors on missing data field and invalid JSON or field type", func(t *testing.T) {
		_, err := ParseOpenAIModels([]byte(`{"status":"ok"}`))
		require.ErrorContains(t, err, "missing data field")

		_, err = ParseOpenAIModels([]byte(`not-json`))
		require.ErrorContains(t, err, "invalid JSON")

		_, err = ParseOpenAIModels([]byte(`{"data":"bad"}`))
		require.ErrorContains(t, err, "invalid OpenAI-compatible data field")
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
