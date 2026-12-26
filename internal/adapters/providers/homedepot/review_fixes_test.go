package homedepot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	hdgo "github.com/keithah/homedepot-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// newTestProvider builds a provider whose pacing sleeps are recorded instead
// of performed, so tests stay fast and can assert on pacing behavior.
func newTestProvider(m *mockClient) *Provider {
	p, _ := newRecordingProvider(m)
	return p
}

func newRecordingProvider(m *mockClient) (*Provider, *[]time.Duration) {
	p := newProvider(m, slog.New(slog.DiscardHandler))
	sleeps := &[]time.Duration{}
	p.sleep = func(ctx context.Context, d time.Duration) error {
		*sleeps = append(*sleeps, d)
		return ctx.Err()
	}
	return p, sleeps
}

func instoreSummary(store, register, date, txn string) hdgo.OrderSummary {
	return hdgo.OrderSummary{
		OrderOrigin:    "instore",
		StoreNumber:    store,
		RegisterNumber: register,
		SalesDate:      date,
		TransactionID:  txn,
	}
}

// --- In-store dedup identity (review P1, order.go:30) ---

func TestOrder_GetID_InstoreDistinguishesRegisterAndDate(t *testing.T) {
	base := &Order{summary: instoreSummary("0100", "07", "2026-07-02T10:00:00Z", "42")}
	otherRegister := &Order{summary: instoreSummary("0100", "08", "2026-07-02T10:00:00Z", "42")}
	otherDate := &Order{summary: instoreSummary("0100", "07", "2026-07-03T10:00:00Z", "42")}

	require.NotEmpty(t, base.GetID())
	assert.NotEqual(t, base.GetID(), otherRegister.GetID(), "same store/txn but different register must not collide")
	assert.NotEqual(t, base.GetID(), otherDate.GetID(), "same store/txn but different sale date must not collide")
}

func TestOrder_GetID_InstoreNormalizesSaleDate(t *testing.T) {
	a := &Order{summary: instoreSummary("0100", "07", "2026-07-02T10:00:00Z", "42")}
	b := &Order{summary: instoreSummary("0100", "07", "2026-07-02", "42")}
	c := &Order{summary: instoreSummary("0100", "07", "2026-07-02T23:59:59.000Z", "42")}
	assert.Equal(t, "hd-instore-0100-07-2026-07-02-42", a.GetID())
	assert.Equal(t, a.GetID(), b.GetID())
	assert.Equal(t, a.GetID(), c.GetID())
}

func TestOrder_GetID_InstoreIncompleteIdentityIsEmpty(t *testing.T) {
	cases := map[string]hdgo.OrderSummary{
		"missing store":    instoreSummary("", "07", "2026-07-02", "42"),
		"missing register": instoreSummary("0100", "", "2026-07-02", "42"),
		"missing date":     instoreSummary("0100", "07", "", "42"),
		"bad date":         instoreSummary("0100", "07", "July 2nd", "42"),
		"missing txn":      instoreSummary("0100", "07", "2026-07-02", ""),
		"blank register":   instoreSummary("0100", "  ", "2026-07-02", "42"),
	}
	for name, s := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, (&Order{summary: s}).GetID())
		})
	}
}

func TestOrder_GetID_OnlineFallsBackToSummaryOrderNumber(t *testing.T) {
	o := &Order{summary: hdgo.OrderSummary{OrderOrigin: "online", OrderNumbers: []string{"WD-9"}}}
	assert.Equal(t, "WD-9", o.GetID())
}

func TestProvider_FetchOrders_RejectsIncompleteInstoreIdentity(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"OK"}, TotalAmount: 10},
			instoreSummary("0100", "", "2026-07-02", "NO-REGISTER"),
		},
		details: map[string]hdgo.OrderDetail{
			"OK":          {OrderNumber: "OK"},
			"NO-REGISTER": {OrderOrigin: "instore"},
		},
	}
	p := newTestProvider(m)

	fetchResult, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	orders := fetchResult.Orders
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "OK", orders[0].GetID())
	require.Len(t, fetchResult.PartialErrors, 1)
	assert.ErrorContains(t, fetchResult.PartialErrors[0], "incomplete order identity")
	assert.Equal(t, 1, m.getOrderCalls, "incomplete in-store identity must be rejected before fetching details")
}

// --- Systemic vs isolated detail failures, pacing, retry (review P1, provider.go:89) ---

func threeOnline() []hdgo.OrderSummary {
	return []hdgo.OrderSummary{
		{OrderOrigin: "online", OrderNumbers: []string{"A"}, TotalAmount: 10},
		{OrderOrigin: "online", OrderNumbers: []string{"B"}, TotalAmount: 10},
		{OrderOrigin: "online", OrderNumbers: []string{"C"}, TotalAmount: 10},
	}
}

func threeDetails() map[string]hdgo.OrderDetail {
	return map[string]hdgo.OrderDetail{"A": {OrderNumber: "A"}, "B": {OrderNumber: "B"}, "C": {OrderNumber: "C"}}
}

func TestProvider_FetchOrders_AllAuthFailAborts(t *testing.T) {
	authErr := &hdgo.AuthError{StatusCode: 401, Body: "expired"}
	m := &mockClient{
		summaries:  threeOnline(),
		detailErrs: map[string]error{"A": authErr, "B": authErr, "C": authErr},
	}
	p := newTestProvider(m)

	fetchResult, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	orders := fetchResult.Orders
	require.Error(t, err)
	assert.Nil(t, orders)
	var hdErr *Error
	require.ErrorAs(t, err, &hdErr)
	assert.Equal(t, ErrorKindAuth, hdErr.Kind)
	assert.Equal(t, 1, m.getOrderCalls, "auth failure is systemic: stop after the first one")
}

func TestProvider_FetchOrders_AllRateLimitedAbortsAfterRetries(t *testing.T) {
	m := &mockClient{
		summaries:  threeOnline(),
		detailErrs: map[string]error{"A": hdgo.ErrRateLimited, "B": hdgo.ErrRateLimited, "C": hdgo.ErrRateLimited},
	}
	p, sleeps := newRecordingProvider(m)

	_, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	require.Error(t, err)
	var hdErr *Error
	require.ErrorAs(t, err, &hdErr)
	assert.Equal(t, ErrorKindRateLimited, hdErr.Kind)
	assert.Equal(t, maxDetailAttempts, m.getOrderCalls, "retry the first order, then abort without touching the rest")
	require.Len(t, *sleeps, maxDetailAttempts-1)
	assert.Greater(t, (*sleeps)[1], (*sleeps)[0], "backoff must grow between retries")
}

func TestProvider_FetchOrders_RateLimitedRetriesThenSucceeds(t *testing.T) {
	m := &mockClient{
		summaries:    threeOnline(),
		details:      threeDetails(),
		detailErrSeq: map[string][]error{"B": {hdgo.ErrRateLimited}},
	}
	p := newTestProvider(m)

	fetchResult, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	orders := fetchResult.Orders
	require.NoError(t, err)
	assert.Len(t, orders, 3)
	assert.Equal(t, 4, m.getOrderCalls)
}

func TestProvider_FetchOrders_PacesDetailRequests(t *testing.T) {
	m := &mockClient{summaries: threeOnline(), details: threeDetails()}
	p, sleeps := newRecordingProvider(m)
	p.rateLimit = 250 * time.Millisecond

	_, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{250 * time.Millisecond, 250 * time.Millisecond}, *sleeps,
		"pause between successive detail requests, not before the first")
}

func TestProvider_FetchOrders_AllIsolatedFailuresReturnError(t *testing.T) {
	notFound := &hdgo.APIError{StatusCode: 404, Body: "nope"}
	m := &mockClient{
		summaries:  threeOnline(),
		detailErrs: map[string]error{"A": notFound, "B": notFound, "C": notFound},
	}
	p := newTestProvider(m)

	_, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	require.Error(t, err, "every detail failing must not look like a successful empty sync")
	assert.Contains(t, err.Error(), "3")
	assert.Equal(t, 3, m.getOrderCalls)
}

func TestProvider_FetchOrders_SystemicErrorsAbort(t *testing.T) {
	cases := map[string]error{
		"network":   &url.Error{Op: "Post", URL: "https://example.invalid", Err: errors.New("connection refused")},
		"5xx":       &hdgo.APIError{StatusCode: 503, Body: "down"},
		"canceled":  fmt.Errorf("request: %w", context.Canceled),
		"forbidden": &hdgo.AuthError{StatusCode: 403, Body: "mfa"},
	}
	for name, sysErr := range cases {
		t.Run(name, func(t *testing.T) {
			m := &mockClient{
				summaries:  threeOnline(),
				details:    threeDetails(),
				detailErrs: map[string]error{"A": sysErr},
			}
			p := newTestProvider(m)
			_, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
			require.Error(t, err)
			assert.Equal(t, 1, m.getOrderCalls)
		})
	}
}

// --- Telemetry-safe errors (review P1, providers.go:96) ---

func TestSanitizeError_StripsBodiesAndPaths(t *testing.T) {
	const secret = "SECRET-alice-PAYLOAD"
	cases := map[string]struct {
		in   error
		kind ErrorKind
	}{
		"auth body":   {&hdgo.AuthError{StatusCode: 401, Body: secret}, ErrorKindAuth},
		"api body":    {&hdgo.APIError{StatusCode: 500, Body: secret}, ErrorKindAPI},
		"path error":  {fmt.Errorf("read cookies %q: %w", "/Users/"+secret+"/cookies.json", &fs.PathError{Op: "open", Path: "/Users/" + secret + "/cookies.json", Err: fs.ErrNotExist}), ErrorKindCookieFile},
		"parse error": {fmt.Errorf("parse cookies: invalid character '%s'", secret), ErrorKindCookieFile},
		"network":     {&url.Error{Op: "Post", URL: "https://x/" + secret, Err: errors.New("dial " + secret)}, ErrorKindNetwork},
		"unknown":     {errors.New("weird " + secret), ErrorKindOther},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := SanitizeError(tc.in)
			require.Error(t, got)
			assert.NotContains(t, got.Error(), secret)
			assert.NotContains(t, got.Error(), "alice")
			var hdErr *Error
			require.ErrorAs(t, got, &hdErr)
			assert.Equal(t, tc.kind, hdErr.Kind)
			// Telemetry SDKs walk the Unwrap chain; it must not expose the raw error.
			for e := errors.Unwrap(got); e != nil; e = errors.Unwrap(e) {
				assert.NotContains(t, e.Error(), secret)
			}
		})
	}
}

func TestSanitizeError_KeepsSafeSentinels(t *testing.T) {
	assert.Contains(t, SanitizeError(hdgo.ErrMissingCustomerCookie).Error(), "THD_CUSTOMER")
	assert.Contains(t, SanitizeError(hdgo.ErrEmptyCookieFile).Error(), "empty")
	assert.True(t, errors.Is(SanitizeError(fmt.Errorf("x: %w", context.DeadlineExceeded)), context.DeadlineExceeded))
	assert.Nil(t, SanitizeError(nil))
}

func TestSanitizeError_AuthMessageClassifiesAsProviderAuth(t *testing.T) {
	msg := strings.ToLower(SanitizeError(&hdgo.AuthError{StatusCode: 401}).Error())
	assert.Contains(t, msg, "cookie")
	assert.Contains(t, msg, "auth")
}

func TestProvider_ErrorsAreSanitized(t *testing.T) {
	const secret = "SECRET-BODY"
	m := &mockClient{listErr: &hdgo.APIError{StatusCode: 500, Body: secret}, healthErr: &hdgo.AuthError{StatusCode: 401, Body: secret}}
	p := newTestProvider(m)

	_, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret)

	err = p.HealthCheck(context.Background())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret)
}

// --- -order-id support (review P2, provider.go:110) ---

func TestProvider_GetOrderDetails_FindsOnlineOrder(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WD-1"}},
			{OrderOrigin: "online", OrderNumbers: []string{"WD-2"}},
		},
		details: map[string]hdgo.OrderDetail{"WD-1": {OrderNumber: "WD-1"}, "WD-2": {OrderNumber: "WD-2", GrandTotalAmount: 12.34}},
	}
	p := newTestProvider(m)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }

	order, err := p.GetOrderDetails(context.Background(), "WD-2")
	require.NoError(t, err)
	assert.Equal(t, "WD-2", order.GetID())
	assert.InDelta(t, 12.34, order.GetTotal(), 0.001)
	assert.Equal(t, 1, m.getOrderCalls, "only the matching order's details are fetched")
	assert.Equal(t, now, m.listEnd)
	assert.Equal(t, now.AddDate(0, 0, -orderLookupDays), m.listStart)
}

func TestProvider_GetOrderDetails_FindsInstoreOrderByCompositeID(t *testing.T) {
	s := instoreSummary("0100", "07", "2026-07-02T10:00:00Z", "42")
	m := &mockClient{
		summaries: []hdgo.OrderSummary{{OrderOrigin: "online", OrderNumbers: []string{"WD-1"}}, s},
		details:   map[string]hdgo.OrderDetail{"42": {OrderOrigin: "instore", GrandTotalAmount: 5}},
	}
	p := newTestProvider(m)

	order, err := p.GetOrderDetails(context.Background(), "hd-instore-0100-07-2026-07-02-42")
	require.NoError(t, err)
	assert.Equal(t, "hd-instore-0100-07-2026-07-02-42", order.GetID())
}

func TestProvider_GetOrderDetails_NotFound(t *testing.T) {
	m := &mockClient{summaries: []hdgo.OrderSummary{{OrderOrigin: "online", OrderNumbers: []string{"WD-1"}}}}
	p := newTestProvider(m)

	_, err := p.GetOrderDetails(context.Background(), "WD-404")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.Equal(t, 0, m.getOrderCalls)
}

func TestProvider_GetOrderDetails_SanitizesErrors(t *testing.T) {
	m := &mockClient{listErr: &hdgo.AuthError{StatusCode: 401, Body: "SECRET"}}
	p := newTestProvider(m)
	_, err := p.GetOrderDetails(context.Background(), "WD-1")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET")
}

// --- Configurable rate limit (review P2, config.go:231) ---

func TestNewProvider_RateLimit(t *testing.T) {
	assert.Equal(t, defaultRateLimit, NewProvider(nil, nil, 0).rateLimit)
	assert.Equal(t, 3*time.Second, NewProvider(nil, nil, 3*time.Second).rateLimit)
}
