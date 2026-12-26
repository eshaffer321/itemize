package amazon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const returnHistoryFixture = `<!doctype html>
<html><head><title>Online Return Center</title></head><body>
  <div class="a-box-group a-spacing-extra-large">
    <div class="a-box a-last"><div class="a-box-inner">
      <div>RETURN CREATED Jun 29, 2026</div>
      <div>REFUND TOTAL $11.36</div>
      <div>ORDER # 112-1111111-2222222</div>
      <div>RMA ID : D8ExampleRRMA</div>
      <div class="a-row">
        <div class="a-column a-span9">
          <div class="a-section"><h4>Return in transit</h4></div>
          <div class="a-fixed-left-grid-col a-col-right">
            <div class="a-row"><a href="/gp/product/B0EXAMPLE1">Insulated Sporty Cup</a></div>
            <div class="a-row"><span>$10.72</span></div>
          </div>
        </div>
        <div class="a-column a-span3 a-span-last">
          <a href="/spr/returns/cart?orderId=112-1111111-2222222&amp;returnSessionId=session">View return/refund status</a>
        </div>
      </div>
    </div></div>
  </div>
  <div class="a-box-group a-spacing-extra-large">
    <div class="a-box a-last"><div class="a-box-inner">
      <div>RETURN CREATED Jun 14, 2026</div>
      <div>REFUND TOTAL $165.95</div>
      <div>ORDER # 112-3333333-4444444</div>
      <div>RMA ID : DrExampleRRMA</div>
      <div class="a-row">
        <div class="a-column a-span9">
          <div class="a-section"><h4>Refund issued</h4></div>
          <div class="a-fixed-left-grid-col a-col-right">
            <div class="a-row"><a href="https://www.amazon.com/gp/product/B0EXAMPLE2">Caterpillar Play Tunnel</a></div>
            <div class="a-row"><span>$156.56</span></div>
          </div>
        </div>
        <a href="/spr/returns/cart?orderId=112-3333333-4444444">View return/refund status</a>
      </div>
    </div></div>
  </div>
  <div class="a-box-group a-spacing-extra-large">
    <div class="a-box a-last"><div class="a-box-inner">
      <div>RETURN CREATED Jul 6, 2026</div>
      <div>ORDER # 112-5555555-6666666</div>
      <div>RMA ID : D2PendingRRMA</div>
      <div class="a-section"><h4>Return requested</h4></div>
      <div class="a-fixed-left-grid-col a-col-right">
        <a href="/gp/product/B0EXAMPLE3">Replacement Power Cord</a>
        <span>$11.95</span>
      </div>
      <a href="/spr/returns/cart?orderId=112-5555555-6666666">View return/refund status</a>
    </div></div>
  </div>
</body></html>`

func TestParseReturnHistory_MapsAmazonReturnRecords(t *testing.T) {
	base, err := url.Parse("https://www.amazon.com")
	require.NoError(t, err)

	returns, err := parseReturnHistory(strings.NewReader(returnHistoryFixture), base)

	require.NoError(t, err)
	require.Len(t, returns, 3)
	assert.Equal(t, ReturnRecord{
		OrderID:        "112-1111111-2222222",
		RMAID:          "D8ExampleRRMA",
		CreatedAt:      time.Date(2026, time.June, 29, 0, 0, 0, 0, time.UTC),
		RefundAmount:   11.36,
		HasRefundTotal: true,
		Status:         "Return in transit",
		Items: []ReturnedItem{{
			ASIN:  "B0EXAMPLE1",
			Name:  "Insulated Sporty Cup",
			Price: 10.72,
		}},
		statusURL: "https://www.amazon.com/spr/returns/cart?orderId=112-1111111-2222222&returnSessionId=session",
	}, returns[0])
	assert.Equal(t, "Refund issued", returns[1].Status)
	assert.Equal(t, 165.95, returns[1].RefundAmount)
	assert.Equal(t, "B0EXAMPLE2", returns[1].Items[0].ASIN)
	assert.Equal(t, "Caterpillar Play Tunnel", returns[1].Items[0].Name)
	assert.False(t, returns[2].HasRefundTotal)
	assert.Zero(t, returns[2].RefundAmount)
	assert.Equal(t, "Return requested", returns[2].Status)
}

func TestReturnHistoryClient_FetchesWithSavedAmazonCookies(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies-wife.json")
	data := `{"cookies":[{"name":"session-id","value":"saved-session","domain":".amazon.com","path":"/"}],"updated_at":"2026-07-16T00:00:00Z"}`
	require.NoError(t, os.WriteFile(cookieFile, []byte(data), 0o600))

	client := &returnHistoryClient{
		httpClient: &http.Client{
			Timeout: time.Second,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				cookie, err := r.Cookie("session-id")
				if !assert.NoError(t, err) {
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    r,
					}, nil
				}
				assert.Equal(t, "saved-session", cookie.Value)
				body := returnHistoryFixture
				if r.URL.Path == "/spr/returns/cart" {
					amount := "$11.36"
					if r.URL.Query().Get("orderId") == "112-3333333-4444444" {
						amount = "$165.95"
					}
					body = fmt.Sprintf(`<html><body><div>%s refund issued on Jul 3, 2026</div></body></html>`, amount)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    r,
				}, nil
			}),
		},
		cookieFile: cookieFile,
		historyURL: amazonReturnHistoryURL,
	}
	returns, err := client.Fetch(context.Background())

	require.NoError(t, err)
	assert.Len(t, returns, 3)
	require.NotNil(t, returns[0].RefundIssuedAt)
	assert.Equal(t, time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC), *returns[0].RefundIssuedAt)
	require.NotNil(t, returns[1].RefundIssuedAt)
	assert.Equal(t, time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC), *returns[1].RefundIssuedAt)
	assert.Nil(t, returns[2].RefundIssuedAt)
}

func TestParseRefundIssuedAtRequiresMatchingRefundAmount(t *testing.T) {
	body := []byte(`<div><span>$14.41</span><span> refund issued on </span><span>Jul 3, 2026</span></div>
		<div><span>$11.36</span><span> refund issued on </span><span>Jul 5, 2026</span></div>`)

	issuedAt, ok := parseRefundIssuedAt(body, 11.36)

	require.True(t, ok)
	assert.Equal(t, time.Date(2026, time.July, 5, 0, 0, 0, 0, time.UTC), issuedAt)
}

func TestNewRefundOrderUsesIssuedDateAndSoleRefundItem(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	record := ReturnRecord{
		OrderID:        "112-1111111-2222222",
		RMAID:          "D8ExampleRRMA",
		RefundAmount:   11.36,
		HasRefundTotal: true,
		RefundIssuedAt: &issuedAt,
		Items:          []ReturnedItem{{ASIN: "B0EXAMPLE1", Name: "Insulated Sporty Cup", Price: 10.72}},
	}

	order := NewRefundOrder(record)

	assert.Equal(t, "amazon-refund:D8ExampleRRMA", order.GetID())
	assert.Equal(t, issuedAt, order.GetDate())
	assert.Equal(t, -11.36, order.GetTotal())
	assert.Equal(t, 11.36, order.GetSubtotal())
	assert.Zero(t, order.GetTax())
	assert.Zero(t, order.GetTip())
	assert.Zero(t, order.GetFees())
	assert.Equal(t, "Amazon", order.GetProviderName())
	assert.Equal(t, record, order.GetRawData())
	assert.Equal(t, record, order.Record())
	require.Len(t, order.GetItems(), 1)
	item := order.GetItems()[0]
	assert.Equal(t, "Insulated Sporty Cup", item.GetName())
	assert.Equal(t, 11.36, item.GetPrice())
	assert.Equal(t, 1.0, item.GetQuantity())
	assert.Equal(t, 11.36, item.GetUnitPrice())
	assert.Equal(t, "B0EXAMPLE1", item.GetSKU())
	assert.Empty(t, item.GetCategory())

	createdAt := time.Date(2026, time.June, 29, 0, 0, 0, 0, time.UTC)
	multiple := NewRefundOrder(ReturnRecord{
		CreatedAt: createdAt,
		Items: []ReturnedItem{
			{ASIN: "one", Name: "One", Price: 3.25},
			{ASIN: "two", Name: "Two", Price: 4.75},
		},
	})
	assert.Equal(t, createdAt, multiple.GetDate())
	assert.Equal(t, 3.25, multiple.GetItems()[0].GetPrice())
}

func TestReturnHistoryClientConstructionAndCookieResolution(t *testing.T) {
	explicit := filepath.Join(t.TempDir(), "cookies.json")
	provider := &Provider{cookieFile: explicit}

	resolved, err := provider.resolvedCookieFile()
	require.NoError(t, err)
	assert.Equal(t, explicit, resolved)

	client := newReturnHistoryClient(explicit)
	assert.Equal(t, explicit, client.cookieFile)
	assert.Equal(t, amazonReturnHistoryURL, client.historyURL)
	assert.Equal(t, 30*time.Second, client.httpClient.Timeout)

	home := t.TempDir()
	t.Setenv("HOME", home)
	provider = &Provider{profile: "wife"}
	resolved, err = provider.resolvedCookieFile()
	require.NoError(t, err)
	assert.Contains(t, resolved, "wife")

	provider = &Provider{}
	resolved, err = provider.resolvedCookieFile()
	require.NoError(t, err)
	assert.NotEmpty(t, resolved)
}

func TestReturnHistoryClient_UsesBrowserFingerprintAndSkipsExpiredCookies(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies-wife.json")
	stored := amazongo.CookieFile{Cookies: []*amazongo.Cookie{
		{Name: "session-id", Value: "active", Domain: ".amazon.com", Path: "/"},
		{Name: "ak_bmsc", Value: "expired", Domain: ".amazon.com", Path: "/", Expires: time.Now().Add(-time.Hour).Unix()},
	}}
	data, err := jsonMarshal(stored)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cookieFile, data, 0o600))

	const browserUserAgent = "Mozilla/5.0 Chrome/143.0.7499.4 Safari/537.36"
	var receivedUserAgent string
	var receivedSecCHUA string
	var receivedSecCHUAMobile string
	var receivedSecCHUAPlatform string
	var receivedCookies string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedUserAgent = r.UserAgent()
		receivedSecCHUA = r.Header.Get("Sec-CH-UA")
		receivedSecCHUAMobile = r.Header.Get("Sec-CH-UA-Mobile")
		receivedSecCHUAPlatform = r.Header.Get("Sec-CH-UA-Platform")
		receivedCookies = r.Header.Get("Cookie")
		_, _ = w.Write([]byte(`<html><title>Online Return Center</title><body></body></html>`))
	}))
	t.Cleanup(server.Close)

	fingerprint := &amazongo.BrowserFingerprint{
		UserAgent:       browserUserAgent,
		SecCHUA:         `"Chromium";v="143", "Not A(Brand";v="24"`,
		SecCHUAMobile:   "?0",
		SecCHUAPlatform: `"macOS"`,
	}
	client := newReturnHistoryClient(cookieFile, fingerprint)
	client.httpClient = server.Client()
	client.historyURL = server.URL
	_, err = client.Fetch(context.Background())

	require.NoError(t, err)
	assert.Equal(t, browserUserAgent, receivedUserAgent)
	assert.Equal(t, fingerprint.SecCHUA, receivedSecCHUA)
	assert.Equal(t, fingerprint.SecCHUAMobile, receivedSecCHUAMobile)
	assert.Equal(t, fingerprint.SecCHUAPlatform, receivedSecCHUAPlatform)
	assert.Contains(t, receivedCookies, "session-id=active")
	assert.NotContains(t, receivedCookies, "ak_bmsc=")
}

func TestReturnHistoryClient_RejectsAmazonSignInPage(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies-wife.json")
	stored := amazongo.CookieFile{Cookies: []*amazongo.Cookie{{Name: "session-id", Value: "expired", Domain: ".amazon.com", Path: "/"}}}
	data, err := jsonMarshal(stored)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cookieFile, data, 0o600))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html><title>Amazon Sign-In</title><input id="ap_email"></html>`))
	}))
	t.Cleanup(server.Close)

	client := &returnHistoryClient{httpClient: server.Client(), cookieFile: cookieFile, historyURL: server.URL}
	_, err = client.Fetch(context.Background())

	require.Error(t, err)
	assert.ErrorIs(t, err, amazongo.ErrSignInRequired)
	assert.True(t, IsSignInRequiredError(err))
	assert.NotNil(t, FatalFetchError(context.Background(), err))
	assert.Contains(t, err.Error(), "return-center authentication required")
}

func TestNormalizeReturnCookieValueSecuresAndUnquotesBrowserCookie(t *testing.T) {
	cookie := &http.Cookie{Name: "browser-cookie", Value: `"saved-session"`}

	normalizeReturnCookieValue(cookie)

	assert.Equal(t, "saved-session", cookie.Value)
	assert.True(t, cookie.Secure)
	assert.True(t, cookie.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, cookie.SameSite)
}

func TestReturnHistoryClientReportsRequestFailures(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies.json")
	require.NoError(t, os.WriteFile(cookieFile, []byte(`{"cookies":[]}`), 0o600))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	client := &returnHistoryClient{httpClient: server.Client(), cookieFile: cookieFile, historyURL: server.URL}
	_, err := client.Fetch(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "return-history request failed")
	assert.Contains(t, err.Error(), "status 503")

	client.historyURL = "://bad-url"
	_, _, err = client.fetchPage(context.Background(), client.historyURL, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create request")
}

func TestReturnHistoryClientRejectsSignInOnReturnDetail(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies.json")
	require.NoError(t, os.WriteFile(cookieFile, []byte(`{"cookies":[]}`), 0o600))

	client := &returnHistoryClient{
		httpClient: &http.Client{
			Timeout: time.Second,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := returnHistoryFixture
				if r.URL.Path == "/spr/returns/cart" {
					body = `<html><input id="ap_email"><input id="ap_password"></html>`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    r,
				}, nil
			}),
		},
		cookieFile: cookieFile,
		historyURL: amazonReturnHistoryURL,
	}
	_, err := client.Fetch(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, amazongo.ErrSignInRequired)
	assert.True(t, IsSignInRequiredError(err))
	assert.Contains(t, err.Error(), "authentication required while reading RMA D8ExampleRRMA")
}

func TestReturnParsingRejectsIncompleteRecordsAndHandlesURLVariants(t *testing.T) {
	returns, err := parseReturnHistory(strings.NewReader(`<div class="a-box-group a-spacing-extra-large">
		<div>RETURN CREATED Not a date</div><div>ORDER # 112-1111111-2222222</div>
		<div class="a-fixed-left-grid-col a-col-right"><a href="/gp/product/B0BADDATE">Item</a></div>
	</div><div class="a-box-group a-spacing-extra-large"><div>RETURN CREATED Jul 1, 2026</div></div>`), nil)
	require.NoError(t, err)
	assert.Empty(t, returns)

	base, err := url.Parse(amazonReturnHistoryURL)
	require.NoError(t, err)
	assert.Equal(t, "https://www.amazon.com/spr/returns/cart?orderId=1", resolveReturnURL(base, "/spr/returns/cart?orderId=1"))
	assert.Equal(t, "https://amazon.com/spr/returns/cart", resolveReturnURL(base, "https://amazon.com/spr/returns/cart"))
	assert.Equal(t, "https://smile.amazon.com/spr/returns/cart", resolveReturnURL(base, "https://smile.amazon.com/spr/returns/cart"))
	assert.Empty(t, resolveReturnURL(base, "https://example.com/detail"))
	assert.Empty(t, resolveReturnURL(base, "http://www.amazon.com/spr/returns/cart"))
	assert.Empty(t, resolveReturnURL(base, "https://notamazon.com/spr/returns/cart"))
	assert.Empty(t, resolveReturnURL(base, "https://www.amazon.com.evil.example/spr/returns/cart"))
	assert.Empty(t, resolveReturnURL(base, "https://user:pass@www.amazon.com/spr/returns/cart"))
	assert.Empty(t, resolveReturnURL(base, "https://www.amazon.com:8443/spr/returns/cart"))
	assert.Empty(t, resolveReturnURL(nil, "https://example.com/detail"))
	assert.Empty(t, resolveReturnURL(nil, "://bad-url"))
	assert.Nil(t, responseURL(nil))
	assert.False(t, isReturnSignInPage(nil, []byte("ordinary return page")))
	assert.True(t, isReturnSignInPage(&url.URL{Path: "/ap/signin"}, nil))

	normalizeReturnCookieValue(nil)
	plain := &http.Cookie{Name: "plain", Value: "value"}
	normalizeReturnCookieValue(plain)
	assert.Equal(t, "value", plain.Value)
}

func TestReturnHistoryClient_RedirectSecurityAndPacing(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies.json")
	require.NoError(t, os.WriteFile(cookieFile, []byte(`{"cookies":[{"name":"session-id","value":"secret","domain":".amazon.com","path":"/"}]}`), 0o600))

	for name, tc := range map[string]struct {
		location    string
		wantErr     string
		absentErr   string
		wantAuth    bool
		wantBlocked bool
	}{
		"blocks redirect to non-Amazon host": {
			location: "https://evil.example/steal",
			wantErr:  "non-Amazon host",
		},
		"blocks redirect downgrade to plain HTTP": {
			location: "http://www.amazon.com/spr/returns/history",
			wantErr:  "https to non-https",
		},
		"blocks redirect to Amazon sign-in wrapping ErrSignInRequired": {
			location:  "https://www.amazon.com/ap/signin?openid.ns=test",
			wantErr:   "sign-in",
			absentErr: "openid.ns=test",
			wantAuth:  true,
		},
		"blocks redirect to Amazon MFA wrapping ErrSignInRequired": {
			location:  "https://www.amazon.com/ap/mfa?arb=secret-mfa",
			wantErr:   "sign-in",
			absentErr: "arb=secret-mfa",
			wantAuth:  true,
		},
		"blocks redirect to Amazon CVF wrapping ErrSignInRequired": {
			location:  "https://www.amazon.com/ap/cvf?token=secret-cvf",
			wantErr:   "sign-in",
			absentErr: "token=secret-cvf",
			wantAuth:  true,
		},
		"blocks redirect to Amazon captcha wrapping ErrBlocked": {
			location:    "https://www.amazon.com/errors/validatecaptcha?amzn=secret-captcha",
			wantErr:     "captcha",
			absentErr:   "amzn=secret-captcha",
			wantBlocked: true,
		},
		"scrubs malformed redirect Location header": {
			location:  "https://user:pass@www.amazon.com:badport/path?secret=123",
			wantErr:   "location header",
			absentErr: "secret=123",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var hitTarget bool
			client := newReturnHistoryClient(cookieFile)
			client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != amazonReturnHistoryURL {
					hitTarget = true
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    r,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{tc.location}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			})
			_, err := client.Fetch(context.Background())
			require.Error(t, err)
			assert.False(t, hitTarget, "redirect target must never receive session cookies")
			assert.Contains(t, strings.ToLower(err.Error()), strings.ToLower(tc.wantErr))
			if tc.absentErr != "" {
				assert.NotContains(t, err.Error(), tc.absentErr)
			}
			if tc.wantAuth {
				assert.ErrorIs(t, err, amazongo.ErrSignInRequired)
			}
			if tc.wantBlocked {
				assert.ErrorIs(t, err, amazongo.ErrBlocked)
			}
		})
	}

	t.Run("paces RMA detail fetches and cancels promptly when ctx expires", func(t *testing.T) {
		var timestamps []time.Time
		client := &returnHistoryClient{
			httpClient: &http.Client{
				Timeout: time.Second,
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					timestamps = append(timestamps, time.Now())
					body := returnHistoryFixture
					if r.URL.Path == "/spr/returns/cart" {
						body = `<html><body><div>$11.36 refund issued on Jul 3, 2026</div></body></html>`
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(body)),
						Request:    r,
					}, nil
				}),
			},
			cookieFile: cookieFile,
			historyURL: amazonReturnHistoryURL,
			rateLimit:  30 * time.Millisecond,
		}
		_, err := client.Fetch(context.Background())
		require.NoError(t, err)
		require.Len(t, timestamps, 3)
		assert.GreaterOrEqual(t, timestamps[2].Sub(timestamps[1]), 20*time.Millisecond)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var detailCalls atomic.Int32
		var timer *time.Timer
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()
		client.rateLimit = 5 * time.Second
		client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/spr/returns/history" {
				detailCalls.Add(1)
			} else {
				timer = time.AfterFunc(50*time.Millisecond, cancel)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(returnHistoryFixture)),
				Request:    r,
			}, nil
		})
		start := time.Now()
		_, err = client.Fetch(ctx)
		elapsed := time.Since(start)
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, detailCalls.Load(), "detail fetch must not run after rate-limit sleep is canceled")
		assert.GreaterOrEqual(t, elapsed, 40*time.Millisecond, "cancel must fire while sleeping inside SleepWithContext")
		assert.Less(t, elapsed, time.Second)
	})
}

func jsonMarshal(value any) ([]byte, error) {
	return json.Marshal(value)
}

func TestRefundOrderUsesCardPortionWhenRefundWasSplitAcrossTenders(t *testing.T) {
	issuedAt := time.Date(2026, time.October, 3, 0, 0, 0, 0, time.UTC)
	record := ReturnRecord{
		OrderID:        "112-1111111-2222222",
		RMAID:          "DsplitRRMA",
		RefundAmount:   42.39,
		HasRefundTotal: true,
		RefundIssuedAt: &issuedAt,
		Items:          []ReturnedItem{{ASIN: "B0EXAMPLE1", Name: "Tumbler", Price: 39.99}},
		RefundTenders: []RefundTender{
			{Date: issuedAt, Amount: 31.24, Last4: "4242", Description: "Prime Visa ****4242"},
			{Date: issuedAt, Amount: 11.15, Description: "Amazon Visa points"},
		},
	}

	assert.InDelta(t, 31.24, record.BankRefundAmount(), 0.001)

	order := NewRefundOrder(record)
	assert.InDelta(t, -31.24, order.GetTotal(), 0.001)
	assert.InDelta(t, 31.24, order.GetSubtotal(), 0.001)
	require.Len(t, order.GetItems(), 1)
	assert.InDelta(t, 31.24, order.GetItems()[0].GetPrice(), 0.001)
	assert.InDelta(t, 31.24, order.GetItems()[0].GetUnitPrice(), 0.001)

	pointsOnly := ReturnRecord{RefundAmount: 11.15, HasRefundTotal: true, RefundTenders: []RefundTender{{Amount: 11.15, Description: "Amazon Visa points"}}}
	assert.Zero(t, pointsOnly.BankRefundAmount())

	withoutBreakdown := ReturnRecord{RefundAmount: 11.36, HasRefundTotal: true}
	assert.InDelta(t, 11.36, withoutBreakdown.BankRefundAmount(), 0.001)
}

func TestAttachRefundTendersAssignsOrderRefundRowsToReturns(t *testing.T) {
	oct3 := time.Date(2026, time.October, 3, 0, 0, 0, 0, time.UTC)
	oct5 := time.Date(2026, time.October, 5, 0, 0, 0, 0, time.UTC)
	refundRow := func(date time.Time, amount float64, last4 string) *amazongo.Transaction {
		method := "Amazon Visa points"
		if last4 != "" {
			method = "Prime Visa ****" + last4
		}
		return &amazongo.Transaction{Date: date, Amount: amount, LastFour: last4, PaymentMethod: method, IsRefund: true}
	}
	charge := func(date time.Time, amount float64, last4 string) *amazongo.Transaction {
		return &amazongo.Transaction{Date: date, Amount: amount, LastFour: last4}
	}
	client := &fakeAmazonClient{transactionsByOrderID: map[string][]*amazongo.Transaction{
		"split-order": {
			refundRow(oct3, 31.24, "4242"), refundRow(oct3, 11.15, ""),
			charge(oct3.AddDate(0, 0, -5), 31.24, "4242"), charge(oct3.AddDate(0, 0, -6), 11.15, ""),
		},
		// The refund row is dated a day after the Return Center's issued date.
		"late-row-order": {refundRow(oct3.AddDate(0, 0, 1), 20.00, "4242")},
		"two-returns-order": {
			refundRow(oct3, 10.00, "4242"),
			refundRow(oct5, 15.00, "4242"), refundRow(oct5, 5.00, ""),
		},
		"same-day-order":  {refundRow(oct3, 30.00, "4242"), refundRow(oct3, 10.00, "")},
		"mismatch-order":  {refundRow(oct3, 7.00, "4242")},
		"no-refund-order": {charge(oct3, 9.00, "4242")},
	}}
	provider := NewProvider(nil, nil)
	provider.client = client
	record := func(orderID, rma string, amount float64, issued *time.Time) ReturnRecord {
		return ReturnRecord{OrderID: orderID, RMAID: rma, RefundAmount: amount, HasRefundTotal: issued != nil, RefundIssuedAt: issued}
	}
	returns := []ReturnRecord{
		record("split-order", "split", 42.39, &oct3),
		record("late-row-order", "late", 20.00, &oct3),
		record("two-returns-order", "first", 10.00, &oct3),
		record("two-returns-order", "second", 20.00, &oct5),
		record("same-day-order", "same-a", 20.00, &oct3),
		record("same-day-order", "same-b", 20.00, &oct3),
		record("mismatch-order", "mismatch", 9.00, &oct3),
		record("no-refund-order", "none", 9.00, &oct3),
		record("pending-order", "pending", 0, nil),
		record("failing-order", "failing", 5.00, &oct3),
	}

	require.NoError(t, provider.attachRefundTenders(context.Background(), returns))

	byRMA := map[string]ReturnRecord{}
	for _, r := range returns {
		byRMA[r.RMAID] = r
	}
	require.Len(t, byRMA["split"].RefundTenders, 2)
	assert.Equal(t, RefundTender{Date: oct3, Amount: 31.24, Last4: "4242", Description: "Prime Visa ****4242"}, byRMA["split"].RefundTenders[0])
	assert.InDelta(t, 31.24, byRMA["split"].BankRefundAmount(), 0.001)
	assert.InDelta(t, 20.00, byRMA["late"].BankRefundAmount(), 0.001)
	require.Len(t, byRMA["late"].RefundTenders, 1)
	assert.InDelta(t, 10.00, byRMA["first"].BankRefundAmount(), 0.001)
	require.Len(t, byRMA["first"].RefundTenders, 1)
	assert.InDelta(t, 15.00, byRMA["second"].BankRefundAmount(), 0.001)
	require.Len(t, byRMA["second"].RefundTenders, 2)
	// Two returns refunded the same day cannot be told apart, and a breakdown
	// that disagrees with the Return Center total is not trusted.
	for _, rma := range []string{"same-a", "same-b", "mismatch", "none", "pending", "failing"} {
		assert.Empty(t, byRMA[rma].RefundTenders, rma)
	}
	assert.InDelta(t, 9.00, byRMA["mismatch"].BankRefundAmount(), 0.001)
	// One request per order, and none for returns without an issued refund.
	assert.Equal(t, map[string]int{
		"split-order": 1, "late-row-order": 1, "two-returns-order": 1, "same-day-order": 1,
		"mismatch-order": 1, "no-refund-order": 1, "failing-order": 1,
	}, client.transactionFetches)
}

func TestAttachRefundTenders_AbortsOnFatalAndContinuesOnTransient(t *testing.T) {
	oct3 := time.Date(2026, time.October, 3, 0, 0, 0, 0, time.UTC)
	makeReturns := func() []ReturnRecord {
		return []ReturnRecord{
			{OrderID: "order-1", RMAID: "RMA1", RefundAmount: 10.00, HasRefundTotal: true, RefundIssuedAt: &oct3},
			{OrderID: "order-2", RMAID: "RMA2", RefundAmount: 20.00, HasRefundTotal: true, RefundIssuedAt: &oct3},
			{OrderID: "order-3", RMAID: "RMA3", RefundAmount: 30.00, HasRefundTotal: true, RefundIssuedAt: &oct3},
		}
	}

	for name, tc := range map[string]struct {
		err         error
		wantTarget  error
		wantSignIn  bool
		wantBlocked bool
	}{
		"sign-in required": {
			err:        fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrSignInRequired),
			wantTarget: amazongo.ErrSignInRequired,
			wantSignIn: true,
		},
		"blocked": {
			err:         fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked),
			wantTarget:  amazongo.ErrBlocked,
			wantBlocked: true,
		},
		"context canceled": {
			err:        context.Canceled,
			wantTarget: context.Canceled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := &fakeAmazonClient{
				fetchTransactionsErrByID: map[string]error{"order-1": tc.err},
				transactionsByOrderID: map[string][]*amazongo.Transaction{
					"order-2": {{Date: oct3, Amount: 20.00, LastFour: "4242", IsRefund: true}},
					"order-3": {{Date: oct3, Amount: 30.00, LastFour: "4242", IsRefund: true}},
				},
			}
			provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)
			returns := makeReturns()

			err := provider.attachRefundTenders(context.Background(), returns)
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.wantTarget)
			assert.Equal(t, tc.wantSignIn, IsSignInRequiredError(err))
			assert.Equal(t, tc.wantBlocked, IsBlockedError(err))
			assert.Equal(t, map[string]int{"order-1": 1}, client.transactionFetches)
			assert.Empty(t, returns[1].RefundTenders)
			assert.Empty(t, returns[2].RefundTenders)
		})
	}

	t.Run("pre-canceled context aborts even when no returns need tender enrichment", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		client := &fakeAmazonClient{}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)
		pendingOnly := []ReturnRecord{{OrderID: "order-pending", RMAID: "RMAP"}}

		err := provider.attachRefundTenders(ctx, pendingOnly)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, client.transactionFetches)
	})

	t.Run("pre-canceled context aborts before fetching any refund transactions", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		client := &fakeAmazonClient{}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		err := provider.attachRefundTenders(ctx, makeReturns())
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, client.transactionFetches)
	})

	t.Run("per-request HTTP timeout with live ctx degrades and enriches orders 2 and 3", func(t *testing.T) {
		perRequestTimeout := fmt.Errorf("failed to fetch transactions: %w", &url.Error{
			Op:  "Get",
			URL: "https://www.amazon.com/cpe/yourpayments/transactions",
			Err: context.DeadlineExceeded,
		})
		client := &fakeAmazonClient{
			fetchTransactionsErrByID: map[string]error{"order-1": perRequestTimeout},
			transactionsByOrderID: map[string][]*amazongo.Transaction{
				"order-2": {{Date: oct3, Amount: 20.00, LastFour: "4242", IsRefund: true}},
				"order-3": {{Date: oct3, Amount: 30.00, LastFour: "4242", IsRefund: true}},
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)
		returns := makeReturns()

		err := provider.attachRefundTenders(context.Background(), returns)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"order-1": 1, "order-2": 1, "order-3": 1}, client.transactionFetches)
		assert.Empty(t, returns[0].RefundTenders)
		require.Len(t, returns[1].RefundTenders, 1)
		require.Len(t, returns[2].RefundTenders, 1)
	})

	t.Run("cancellation during last refund transaction fetch aborts before attaching tenders", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &fakeAmazonClient{
			onFetchTransactions: func(string) {
				cancel()
			},
			transactionsByOrderID: map[string][]*amazongo.Transaction{
				"order-1": {{Date: oct3, Amount: 10.00, LastFour: "4242", IsRefund: true}},
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)
		returns := makeReturns()[:1]

		err := provider.attachRefundTenders(ctx, returns)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, returns[0].RefundTenders)
	})

	t.Run("non-fatal error on order 1 still enriches orders 2 and 3", func(t *testing.T) {
		client := &fakeAmazonClient{
			fetchTransactionsErrByID: map[string]error{"order-1": errors.New("temporary glitch")},
			transactionsByOrderID: map[string][]*amazongo.Transaction{
				"order-2": {{Date: oct3, Amount: 20.00, LastFour: "4242", IsRefund: true}},
				"order-3": {{Date: oct3, Amount: 30.00, LastFour: "4242", IsRefund: true}},
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)
		returns := makeReturns()

		err := provider.attachRefundTenders(context.Background(), returns)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"order-1": 1, "order-2": 1, "order-3": 1}, client.transactionFetches)
		assert.Empty(t, returns[0].RefundTenders)
		require.Len(t, returns[1].RefundTenders, 1)
		require.Len(t, returns[2].RefundTenders, 1)
	})
}

func TestProvider_FetchReturnsPropagatesFatalAttachRefundTenderError(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies-wife.json")
	writeAmazonCookieFile(t, cookieFile, []*amazongo.Cookie{
		{Name: "session-id", Value: "saved-session", Domain: ".amazon.com", Path: "/"},
	})

	orig := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := returnHistoryFixture
		if req.URL.Path == "/spr/returns/cart" {
			amount := "$11.36"
			if req.URL.Query().Get("orderId") == "112-3333333-4444444" {
				amount = "$165.95"
			}
			body = fmt.Sprintf(`<html><body><div>%s refund issued on Jul 3, 2026</div></body></html>`, amount)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewBufferString(body)),
			Request:    req,
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = orig })

	client := &fakeAmazonClient{
		fetchTransactionsErrByID: map[string]error{
			"112-1111111-2222222": fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked),
		},
	}
	provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife", CookieFile: cookieFile}, client)
	provider.rateLimit = 0

	records, err := provider.FetchReturns(context.Background())
	require.Error(t, err)
	assert.Nil(t, records)
	assert.ErrorIs(t, err, amazongo.ErrBlocked)
	assert.True(t, IsBlockedError(err))
	assert.Equal(t, map[string]int{"112-1111111-2222222": 1}, client.transactionFetches)
}

func TestRefundOrder_GetOrderReference(t *testing.T) {
	refund := NewRefundOrder(ReturnRecord{
		OrderID: "112-8585165-6989818",
		RMAID:   "D8ExampleRRMA",
	})
	assert.Equal(t, "https://www.amazon.com/gp/css/order-details?orderID=112-8585165-6989818", refund.GetOrderReference())
	assert.Equal(t, "", NewRefundOrder(ReturnRecord{RMAID: "D8ExampleRRMA"}).GetOrderReference())

	var nilRefund *RefundOrder
	assert.Equal(t, "", nilRefund.GetOrderReference())
}
