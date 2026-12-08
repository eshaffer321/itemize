package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"
)

const posthogRequestTimeout = 2 * time.Second

type posthogCapturePayload struct {
	APIKey     string         `json:"api_key"`
	Event      string         `json:"event"`
	DistinctID string         `json:"distinct_id"`
	Timestamp  string         `json:"timestamp"`
	Properties map[string]any `json:"properties"`
}

// posthogClient sends anonymous usage events to PostHog's Capture API without
// blocking CLI commands. Errors are always non-fatal.
type posthogClient struct {
	apiKey     string
	endpoint   string
	distinctID string
	httpClient *http.Client
	wg         sync.WaitGroup
}

func newPostHogClient(apiKey, host, distinctID string, httpClient *http.Client) *posthogClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: posthogRequestTimeout}
	}
	endpoint := strings.TrimRight(strings.TrimSpace(host), "/") + "/capture/"
	return &posthogClient{
		apiKey:     strings.TrimSpace(apiKey),
		endpoint:   endpoint,
		distinctID: distinctID,
		httpClient: httpClient,
	}
}

func (c *posthogClient) Capture(event string, props map[string]any) {
	if c == nil || c.apiKey == "" || c.endpoint == "/capture/" || event == "" {
		return
	}

	sanitized := make(map[string]any, len(props)+5)
	for k, v := range props {
		if k == "" || k == "$process_person_profile" {
			continue
		}
		if s, ok := v.(string); ok {
			if s == "" || hasSensitiveValue(s) {
				continue
			}
		}
		sanitized[k] = v
	}

	// Process as anonymous events (no person profiles stored) while keeping a
	// stable random distinct_id for accurate DAU/WAU/MAU calculations.
	sanitized["$process_person_profile"] = false
	sanitized["version"] = releaseVersion()
	sanitized["environment"] = environmentName()
	sanitized["os"] = runtime.GOOS
	sanitized["arch"] = runtime.GOARCH

	payload := posthogCapturePayload{
		APIKey:     c.apiKey,
		Event:      event,
		DistinctID: c.distinctID,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
		Properties: sanitized,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return
	}

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), posthogRequestTimeout)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
}

// Flush waits up to timeout for in-flight PostHog requests to finish.
func (c *posthogClient) Flush(timeout time.Duration) {
	if c == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}
