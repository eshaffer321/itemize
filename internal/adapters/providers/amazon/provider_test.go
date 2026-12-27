package amazon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProvider_ImplementsInterface verifies the provider implements the interface.
func TestProvider_ImplementsInterface(t *testing.T) {
	var _ providers.OrderProvider = (*Provider)(nil)
}

func TestProvider_Name(t *testing.T) {
	provider := NewProvider(nil, nil)
	assert.Equal(t, "amazon", provider.Name())
	assert.Equal(t, "Amazon", provider.DisplayName())
}

func TestProvider_WithConfig(t *testing.T) {
	fingerprint := &amazongo.BrowserFingerprint{UserAgent: "configured-browser"}
	provider := NewProvider(nil, &ProviderConfig{
		Profile:            "wife",
		CookieFile:         "/tmp/amazon-cookies.json",
		BrowserFingerprint: fingerprint,
	})

	assert.Equal(t, "wife", provider.profile)
	assert.Equal(t, "/tmp/amazon-cookies.json", provider.cookieFile)
	require.NotNil(t, provider.fingerprint)
	assert.Equal(t, *fingerprint, *provider.fingerprint)
}

func TestNewProvider_RejectsUnsafeProfile(t *testing.T) {
	provider := NewProvider(nil, &ProviderConfig{Profile: "wife;rm-rf"})
	assert.Empty(t, provider.profile)
}

func TestProvider_UsesGuidedSetupBrowserVersionForHealthCheck(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profileDir := filepath.Join(home, ".itemize", "amazon", "wife")
	require.NoError(t, os.MkdirAll(profileDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(profileDir, "Last Version"), []byte("143.0.7499.4"), 0o600))

	cookieFile := filepath.Join(t.TempDir(), "cookies-wife.json")
	writeAmazonCookieFile(t, cookieFile, []*amazongo.Cookie{
		{Name: "session-id", Value: "session", Domain: ".amazon.com", Path: "/"},
		{Name: "session-token", Value: "token", Domain: ".amazon.com", Path: "/"},
		{Name: "ubid-main", Value: "ubid", Domain: ".amazon.com", Path: "/"},
		{Name: "at-main", Value: "at", Domain: ".amazon.com", Path: "/"},
	})

	var userAgent string
	var secCHUA string
	var secCHUAMobile string
	var secCHUAPlatform string
	originalTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		userAgent = req.UserAgent()
		secCHUA = req.Header.Get("Sec-CH-UA")
		secCHUAMobile = req.Header.Get("Sec-CH-UA-Mobile")
		secCHUAPlatform = req.Header.Get("Sec-CH-UA-Platform")
		return amazonOrdersResponse(req), nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	provider := NewProvider(nil, &ProviderConfig{Profile: "wife", CookieFile: cookieFile})
	require.NoError(t, provider.HealthCheck(context.Background()))
	assert.Contains(t, userAgent, "Chrome/143.0.7499.4")
	assert.Equal(t, `"Chromium";v="143", "Not A(Brand";v="24"`, secCHUA)
	assert.Equal(t, "?0", secCHUAMobile)
	assert.Equal(t, `"macOS"`, secCHUAPlatform)
}

func TestProvider_ResolvesSavedBrowserFingerprint(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies-wife.json")
	saved := amazongo.BrowserFingerprint{
		UserAgent:       "saved-browser",
		SecCHUA:         `"Chromium";v="143"`,
		SecCHUAMobile:   "?0",
		SecCHUAPlatform: `"macOS"`,
	}
	store, err := amazongo.NewCookieStore(cookieFile)
	require.NoError(t, err)
	store.SetBrowserFingerprint(saved)
	require.NoError(t, store.Save())

	provider := NewProvider(nil, &ProviderConfig{Profile: "wife", CookieFile: cookieFile})
	resolved, err := provider.resolveBrowserFingerprint(cookieFile)

	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, saved, *resolved)
}

func TestProvider_ResolvesExplicitBrowserFingerprintBeforeSavedSession(t *testing.T) {
	explicit := &amazongo.BrowserFingerprint{UserAgent: "explicit-browser"}
	provider := NewProvider(nil, &ProviderConfig{BrowserFingerprint: explicit})

	resolved, err := provider.resolveBrowserFingerprint(filepath.Join(t.TempDir(), "missing.json"))

	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, *explicit, *resolved)
	assert.NotSame(t, explicit, resolved)
}

func TestProvider_NoProfileOrSavedFingerprintUsesAmazonGoDefault(t *testing.T) {
	provider := NewProvider(nil, nil)

	resolved, err := provider.resolveBrowserFingerprint(filepath.Join(t.TempDir(), "missing.json"))

	require.NoError(t, err)
	assert.Nil(t, resolved)
}

func TestGuidedSetupBrowserFingerprintRejectsInvalidVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profileDir := filepath.Join(home, ".itemize", "amazon", "wife")
	require.NoError(t, os.MkdirAll(profileDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(profileDir, "Last Version"), []byte("../unsafe"), 0o600))

	_, err := guidedSetupBrowserFingerprint("wife")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid Chromium version")
}

func TestProvider_IgnoresExpiredCookiesDuringHealthCheck(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies-wife.json")
	writeAmazonCookieFile(t, cookieFile, []*amazongo.Cookie{
		{Name: "session-id", Value: "session", Domain: ".amazon.com", Path: "/"},
		{Name: "session-token", Value: "token", Domain: ".amazon.com", Path: "/"},
		{Name: "ubid-main", Value: "ubid", Domain: ".amazon.com", Path: "/"},
		{Name: "at-main", Value: "at", Domain: ".amazon.com", Path: "/"},
		{Name: "ak_bmsc", Value: "expired-antibot", Domain: ".amazon.com", Path: "/", Expires: time.Now().Add(-time.Hour).Unix()},
	})

	var cookieHeader string
	originalTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cookieHeader = req.Header.Get("Cookie")
		return amazonOrdersResponse(req), nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	provider := NewProvider(nil, &ProviderConfig{CookieFile: cookieFile})
	require.NoError(t, provider.HealthCheck(context.Background()))
	assert.NotContains(t, cookieHeader, "ak_bmsc=")
}

func TestProvider_FetchOrdersUsesAmazonGoClientAndTransactions(t *testing.T) {
	orderDate := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	txDate := time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC)
	client := &fakeAmazonClient{
		orders: []*amazongo.Order{
			{
				ID:           "114-9733092-9360267",
				Date:         orderDate,
				Total:        44.91,
				Subtotal:     42.37,
				Tax:          2.54,
				ShippingFees: 0,
				Items: []*amazongo.OrderItem{
					{Name: "Cable", Price: 14.99, Quantity: 1, UnitPrice: 14.99},
					{Name: "Adapter", UnitPrice: 13.69, Quantity: 2},
				},
			},
		},
		transactionsByOrderID: map[string][]*amazongo.Transaction{
			"114-9733092-9360267": {
				{
					OrderID:       "114-9733092-9360267",
					Date:          txDate,
					Amount:        44.91,
					PaymentMethod: "Prime Visa ****1211",
					LastFour:      "1211",
					Status:        "Completed",
				},
			},
		},
	}
	provider := NewProviderWithClient(nil, nil, client)

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate:      orderDate.AddDate(0, 0, -1),
		EndDate:        orderDate.AddDate(0, 0, 1),
		MaxOrders:      10,
		IncludeDetails: true,
	})
	orders := fetchResult.Orders

	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, amazongo.FetchOptions{
		StartDate:      orderDate.AddDate(0, 0, -1),
		EndDate:        orderDate.AddDate(0, 0, 1),
		MaxOrders:      10,
		IncludeDetails: true,
	}, client.fetchOptions)

	amazonOrder, ok := orders[0].(*Order)
	require.True(t, ok)
	assert.Equal(t, "114-9733092-9360267", amazonOrder.GetID())
	assert.Equal(t, orderDate, amazonOrder.GetDate())
	assert.Equal(t, 44.91, amazonOrder.GetTotal())
	assert.Equal(t, 42.37, amazonOrder.GetSubtotal())
	assert.Equal(t, 2.54, amazonOrder.GetTax())

	items := amazonOrder.GetItems()
	require.Len(t, items, 2)
	assert.Equal(t, "Cable", items[0].GetName())
	assert.Equal(t, 14.99, items[0].GetPrice())
	assert.Equal(t, "Adapter", items[1].GetName())
	assert.Equal(t, 27.38, items[1].GetPrice())

	charges, err := amazonOrder.GetFinalCharges()
	require.NoError(t, err)
	assert.Equal(t, []float64{44.91}, charges)
	assert.Equal(t, []time.Time{txDate}, amazonOrder.GetFinalChargeDates())
	assert.True(t, client.cookiesSaved)
}

func TestProvider_FetchOrdersKeepsOrderWhenTransactionsFail(t *testing.T) {
	cause := errors.New("temporary transactions parse error")
	client := &fakeAmazonClient{
		orders: []*amazongo.Order{
			{ID: "114-0000000-0000000", Date: time.Now(), Total: 50},
		},
		fetchTransactionsErr: cause,
	}
	provider := NewProviderWithClient(nil, nil, client)

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
	orders := fetchResult.Orders

	require.NoError(t, err)
	require.Len(t, orders, 1)
	amazonOrder := orders[0].(*Order)
	charges, err := amazonOrder.GetFinalCharges()
	assert.Nil(t, charges)
	assert.ErrorIs(t, err, ErrTransactionsUnavailable)
	assert.ErrorIs(t, err, cause)
	assert.NotErrorIs(t, err, ErrPaymentPending)

	nonBank, err := amazonOrder.GetNonBankAmount()
	assert.Zero(t, nonBank)
	assert.ErrorIs(t, err, ErrTransactionsUnavailable)
	assert.ErrorIs(t, err, cause)
}

func TestProvider_FetchOrdersGenuineEmptyTransactionsStillReturnsPending(t *testing.T) {
	client := &fakeAmazonClient{
		orders: []*amazongo.Order{
			{ID: "114-0000000-0000001", Date: time.Now(), Total: 50},
		},
	}
	provider := NewProviderWithClient(nil, nil, client)

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
	orders := fetchResult.Orders

	require.NoError(t, err)
	require.Len(t, orders, 1)
	amazonOrder := orders[0].(*Order)
	charges, err := amazonOrder.GetFinalCharges()
	assert.Nil(t, charges)
	assert.ErrorIs(t, err, ErrPaymentPending)
	assert.NotErrorIs(t, err, ErrTransactionsUnavailable)

	nonBank, err := amazonOrder.GetNonBankAmount()
	require.NoError(t, err)
	assert.Zero(t, nonBank)
}

func TestProvider_FetchOrdersReturnsHealthCheckError(t *testing.T) {
	client := &fakeAmazonClient{healthErr: errors.New("missing essential cookies")}
	provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
	orders := fetchResult.Orders

	require.Error(t, err)
	assert.Nil(t, orders)
	assert.Contains(t, err.Error(), "amazon auth check failed")
	assert.Contains(t, err.Error(), "itemize amazon setup -account wife")
	assert.True(t, client.healthChecked)
}

func TestProvider_FetchOrdersRewordsExpiredCookieError(t *testing.T) {
	client := &fakeAmazonClient{healthErr: errors.New("authentication failed: cookies are expired, please re-import cookies from browser")}
	provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

	_, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "amazon auth check failed")
	assert.Contains(t, err.Error(), "Amazon rejected the saved cookies or opened a sign-in page")
	assert.NotContains(t, err.Error(), "cookies are expired")
}

func TestProvider_FailedHealthCheckDoesNotOverwriteSavedCookies(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies-wife.json")
	stored := amazongo.CookieFile{
		Cookies: []*amazongo.Cookie{
			{Name: "session-id", Value: "original-session-id", Domain: ".amazon.com", Path: "/"},
			{Name: "session-token", Value: "original-session-token", Domain: ".amazon.com", Path: "/"},
			{Name: "ubid-main", Value: "original-ubid", Domain: ".amazon.com", Path: "/"},
			{Name: "at-main", Value: "original-at", Domain: ".amazon.com", Path: "/"},
		},
		UpdatedAt: time.Now(),
	}
	data, err := json.Marshal(stored)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cookieFile, data, 0o600))

	originalTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Set-Cookie": []string{"session-token=poisoned-by-sign-in; Path=/; Domain=.amazon.com"},
			},
			Body:    io.NopCloser(strings.NewReader(`<html><title>Amazon Sign-In</title><input id="ap_email"></html>`)),
			Request: req,
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	provider := NewProvider(nil, &ProviderConfig{Profile: "wife", CookieFile: cookieFile})
	_, err = provider.FetchOrders(context.Background(), providers.FetchOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "amazon auth check failed")

	after, err := os.ReadFile(cookieFile)
	require.NoError(t, err)
	var saved amazongo.CookieFile
	require.NoError(t, json.Unmarshal(after, &saved))
	for _, cookie := range saved.Cookies {
		if cookie.Name == "session-token" {
			assert.Equal(t, "original-session-token", cookie.Value)
			return
		}
	}
	t.Fatal("saved session-token cookie not found")
}

func TestProvider_HealthCheckRewordsExpiredCookieError(t *testing.T) {
	client := &fakeAmazonClient{healthErr: errors.New("authentication failed: cookies are expired, please re-import cookies from browser")}
	provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

	err := provider.HealthCheck(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Amazon rejected the saved cookies or opened a sign-in page")
	assert.NotContains(t, err.Error(), "cookies are expired")
}

func TestProvider_HealthCheckPreservesSignInAndBlockedSentinels(t *testing.T) {
	t.Run("sign-in sentinel preserves errors.Is and rewords expired cookies", func(t *testing.T) {
		client := &fakeAmazonClient{
			healthErr: fmt.Errorf("authentication failed: cookies are expired: %w", amazongo.ErrSignInRequired),
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		err := provider.HealthCheck(context.Background())

		require.Error(t, err)
		assert.ErrorIs(t, err, amazongo.ErrSignInRequired)
		assert.True(t, IsSignInRequiredError(err))
		assert.False(t, IsBlockedError(err))
		assert.Contains(t, err.Error(), "amazon auth check failed:")
		assert.Contains(t, err.Error(), "Amazon rejected the saved cookies or opened a sign-in page")
		assert.Contains(t, err.Error(), "itemize amazon setup -account wife")
		assert.NotContains(t, err.Error(), "cookies are expired")
	})

	t.Run("blocked sentinel does not claim auth failure or suggest setup", func(t *testing.T) {
		client := &fakeAmazonClient{
			healthErr: fmt.Errorf("health check failed: unexpected status 503: %w", amazongo.ErrBlocked),
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		err := provider.HealthCheck(context.Background())

		require.Error(t, err)
		assert.ErrorIs(t, err, amazongo.ErrBlocked)
		assert.True(t, IsBlockedError(err))
		assert.False(t, IsSignInRequiredError(err))
		assert.NotContains(t, err.Error(), "amazon auth check failed")
		assert.NotContains(t, err.Error(), "itemize amazon setup")
	})

	t.Run("per-request HTTP timeout does not claim auth failure or suggest setup", func(t *testing.T) {
		timeoutErr := fmt.Errorf("health check failed: %w", &url.Error{
			Op:  "Get",
			URL: "https://www.amazon.com/your-orders/orders",
			Err: context.DeadlineExceeded,
		})
		client := &fakeAmazonClient{healthErr: timeoutErr}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		err := provider.HealthCheck(context.Background())

		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotContains(t, err.Error(), "amazon auth check failed")
		assert.NotContains(t, err.Error(), "itemize amazon setup")
	})
}

func TestProvider_FetchOrdersFailsFastOnFatalTransactionErrors(t *testing.T) {
	threeOrders := []*amazongo.Order{
		{ID: "114-0000000-0000001", Date: time.Now(), Total: 10},
		{ID: "114-0000000-0000002", Date: time.Now(), Total: 20},
		{ID: "114-0000000-0000003", Date: time.Now(), Total: 30},
	}

	t.Run("ErrSignInRequired stops after 1 call and skips SaveCookies", func(t *testing.T) {
		client := &fakeAmazonClient{
			orders: threeOrders,
			fetchTransactionsErrByID: map[string]error{
				"114-0000000-0000001": fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrSignInRequired),
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		orders := fetchResult.Orders

		require.Error(t, err)
		assert.Nil(t, orders)
		assert.ErrorIs(t, err, amazongo.ErrSignInRequired)
		assert.True(t, IsSignInRequiredError(err))
		assert.False(t, IsBlockedError(err))
		assert.Contains(t, err.Error(), "amazon auth check failed:")
		assert.Contains(t, err.Error(), "itemize amazon setup -account wife")
		assert.Equal(t, map[string]int{"114-0000000-0000001": 1}, client.transactionFetches)
		assert.False(t, client.cookiesSaved)
	})

	t.Run("ErrBlocked stops after 1 call and skips SaveCookies", func(t *testing.T) {
		client := &fakeAmazonClient{
			orders: threeOrders,
			fetchTransactionsErrByID: map[string]error{
				"114-0000000-0000001": fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked),
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		orders := fetchResult.Orders

		require.Error(t, err)
		assert.Nil(t, orders)
		assert.ErrorIs(t, err, amazongo.ErrBlocked)
		assert.True(t, IsBlockedError(err))
		assert.False(t, IsSignInRequiredError(err))
		assert.NotContains(t, err.Error(), "amazon auth check failed")
		assert.NotContains(t, err.Error(), "itemize amazon setup")
		assert.Equal(t, map[string]int{"114-0000000-0000001": 1}, client.transactionFetches)
		assert.False(t, client.cookiesSaved)
	})

	t.Run("context.Canceled mid-loop aborts immediately instead of marking orders unavailable", func(t *testing.T) {
		client := &fakeAmazonClient{
			orders: threeOrders,
			fetchTransactionsErrByID: map[string]error{
				"114-0000000-0000001": context.Canceled,
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		orders := fetchResult.Orders

		require.Error(t, err)
		assert.Nil(t, orders)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, map[string]int{"114-0000000-0000001": 1}, client.transactionFetches)
		assert.False(t, client.cookiesSaved)
	})

	t.Run("canceled context between orders stops before fetching next order", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &fakeAmazonClient{
			orders: threeOrders,
			onFetchTransactions: func(orderID string) {
				if orderID == "114-0000000-0000001" {
					cancel()
				}
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		fetchResult, err := provider.FetchOrders(ctx, providers.FetchOptions{IncludeDetails: true})
		orders := fetchResult.Orders
		require.Error(t, err)
		assert.Nil(t, orders)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, map[string]int{"114-0000000-0000001": 1}, client.transactionFetches)
		assert.False(t, client.cookiesSaved)
	})

	t.Run("per-request HTTP timeout with live ctx degrades per order instead of aborting FetchOrders", func(t *testing.T) {
		perRequestTimeout := fmt.Errorf("failed to fetch transactions: %w", &url.Error{
			Op:  "Get",
			URL: "https://www.amazon.com/cpe/yourpayments/transactions",
			Err: context.DeadlineExceeded,
		})
		client := &fakeAmazonClient{
			orders: threeOrders[:2],
			fetchTransactionsErrByID: map[string]error{
				"114-0000000-0000001": perRequestTimeout,
			},
			transactionsByOrderID: map[string][]*amazongo.Transaction{
				"114-0000000-0000002": {{Amount: 20, LastFour: "1211", Status: "Completed"}},
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		orders := fetchResult.Orders
		require.NoError(t, err)
		require.Len(t, orders, 2)
		assert.Equal(t, map[string]int{
			"114-0000000-0000001": 1,
			"114-0000000-0000002": 1,
		}, client.transactionFetches)
		assert.True(t, client.cookiesSaved)

		_, err1 := orders[0].(*Order).GetFinalCharges()
		assert.ErrorIs(t, err1, ErrTransactionsUnavailable)
		assert.ErrorIs(t, err1, context.DeadlineExceeded)

		charges2, err2 := orders[1].(*Order).GetFinalCharges()
		require.NoError(t, err2)
		assert.Equal(t, []float64{20}, charges2)
	})

	t.Run("expired caller ctx deadline aborts FetchOrders immediately before HealthCheck", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		client := &fakeAmazonClient{
			orders: threeOrders,
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		fetchResult, err := provider.FetchOrders(ctx, providers.FetchOptions{IncludeDetails: true})
		orders := fetchResult.Orders
		require.Error(t, err)
		assert.Nil(t, orders)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.False(t, client.healthChecked)
		assert.Empty(t, client.transactionFetches)
		assert.False(t, client.cookiesSaved)
	})

	t.Run("cancellation during empty FetchOrders aborts without saving cookies", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &fakeAmazonClient{
			onFetchOrders: func() {
				cancel()
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		fetchResult, err := provider.FetchOrders(ctx, providers.FetchOptions{IncludeDetails: true})
		orders := fetchResult.Orders
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, orders)
		assert.False(t, client.cookiesSaved)

		// Empty result with a live context still succeeds and saves cookies.
		liveClient := &fakeAmazonClient{}
		liveProvider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, liveClient)
		liveResult, err := liveProvider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		liveOrders := liveResult.Orders
		require.NoError(t, err)
		assert.Empty(t, liveOrders)
		assert.True(t, liveClient.cookiesSaved)
		assert.Nil(t, FatalFetchError(context.Background(), nil))
	})

	t.Run("cancellation during sole order transaction fetch aborts without saving cookies", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &fakeAmazonClient{
			orders: threeOrders[:1],
			onFetchTransactions: func(string) {
				cancel()
			},
			transactionsByOrderID: map[string][]*amazongo.Transaction{
				"114-0000000-0000001": {{Amount: 10, LastFour: "1211", Status: "Completed"}},
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		fetchResult, err := provider.FetchOrders(ctx, providers.FetchOptions{IncludeDetails: true})
		orders := fetchResult.Orders
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, orders)
		assert.False(t, client.cookiesSaved)
	})

	t.Run("non-sentinel error after context cancel still aborts with ctx.Err", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &fakeAmazonClient{
			orders: threeOrders,
			onFetchTransactions: func(orderID string) {
				if orderID == "114-0000000-0000001" {
					cancel()
				}
			},
			fetchTransactionsErrByID: map[string]error{
				"114-0000000-0000001": errors.New("connection reset while canceling"),
			},
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		fetchResult, err := provider.FetchOrders(ctx, providers.FetchOptions{IncludeDetails: true})
		orders := fetchResult.Orders
		require.Error(t, err)
		assert.Nil(t, orders)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, map[string]int{"114-0000000-0000001": 1}, client.transactionFetches)
		assert.False(t, client.cookiesSaved)
	})

	t.Run("client.FetchOrders returning non-fatal error wraps with prefix", func(t *testing.T) {
		cause := errors.New("unexpected upstream EOF")
		client := &fakeAmazonClient{fetchOrdersErr: cause}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		_, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		require.Error(t, err)
		assert.ErrorIs(t, err, cause)
		assert.Contains(t, err.Error(), "failed to fetch Amazon orders")
		assert.False(t, IsSignInRequiredError(err))
		assert.False(t, IsBlockedError(err))
	})

	t.Run("client.FetchOrders returning ErrSignInRequired or ErrBlocked wraps cleanly", func(t *testing.T) {
		signInClient := &fakeAmazonClient{
			fetchOrdersErr: fmt.Errorf("failed to fetch order details: %w", amazongo.ErrSignInRequired),
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, signInClient)
		_, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		require.Error(t, err)
		assert.ErrorIs(t, err, amazongo.ErrSignInRequired)
		assert.Contains(t, err.Error(), "itemize amazon setup -account wife")
		assert.False(t, signInClient.cookiesSaved)

		blockedClient := &fakeAmazonClient{
			fetchOrdersErr: fmt.Errorf("failed to fetch order details: %w", amazongo.ErrBlocked),
		}
		provider = NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, blockedClient)
		_, err = provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		require.Error(t, err)
		assert.ErrorIs(t, err, amazongo.ErrBlocked)
		assert.NotContains(t, err.Error(), "itemize amazon setup")
		assert.False(t, blockedClient.cookiesSaved)
	})
}

func TestProvider_GetOrderDetailsFailsFastOnSignInAndBlocked(t *testing.T) {
	t.Run("expired caller ctx aborts before FetchOrder", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		client := &fakeAmazonClient{}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		order, err := provider.GetOrderDetails(ctx, "114-1")
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, order)
		assert.Empty(t, client.detailOrderID)
		assert.False(t, client.cookiesSaved)
	})

	t.Run("FetchOrder returns ErrBlocked", func(t *testing.T) {
		client := &fakeAmazonClient{
			fetchOrderErr: fmt.Errorf("robot check: %w", amazongo.ErrBlocked),
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		order, err := provider.GetOrderDetails(context.Background(), "114-1")
		require.Error(t, err)
		assert.Nil(t, order)
		assert.ErrorIs(t, err, amazongo.ErrBlocked)
		assert.NotContains(t, err.Error(), "itemize amazon setup")
		assert.False(t, client.cookiesSaved)
	})

	t.Run("FetchTransactions returns ErrSignInRequired", func(t *testing.T) {
		client := &fakeAmazonClient{
			detailOrder:          &amazongo.Order{ID: "114-1", Date: time.Now(), Total: 10},
			fetchTransactionsErr: fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrSignInRequired),
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		order, err := provider.GetOrderDetails(context.Background(), "114-1")
		require.Error(t, err)
		assert.Nil(t, order)
		assert.ErrorIs(t, err, amazongo.ErrSignInRequired)
		assert.Contains(t, err.Error(), "itemize amazon setup -account wife")
		assert.False(t, client.cookiesSaved)
	})

	t.Run("FetchTransactions returns ErrBlocked", func(t *testing.T) {
		client := &fakeAmazonClient{
			detailOrder:          &amazongo.Order{ID: "114-1", Date: time.Now(), Total: 10},
			fetchTransactionsErr: fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked),
		}
		provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

		order, err := provider.GetOrderDetails(context.Background(), "114-1")
		require.Error(t, err)
		assert.Nil(t, order)
		assert.ErrorIs(t, err, amazongo.ErrBlocked)
		assert.NotContains(t, err.Error(), "itemize amazon setup")
		assert.False(t, client.cookiesSaved)
	})
}

func TestProvider_GetOrderDetailsFetchesOrderWithTransactions(t *testing.T) {
	client := &fakeAmazonClient{
		detailOrder: &amazongo.Order{
			ID:       "114-9733092-9360267",
			Date:     time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC),
			Total:    12.34,
			Subtotal: 11.11,
			Tax:      1.23,
			Items:    []*amazongo.OrderItem{{Name: "Notebook", Price: 11.11, Quantity: 1}},
		},
		transactionsByOrderID: map[string][]*amazongo.Transaction{
			"114-9733092-9360267": {
				{Amount: 12.34, LastFour: "1211", Status: "Completed"},
			},
		},
	}
	provider := NewProviderWithClient(nil, nil, client)

	order, err := provider.GetOrderDetails(context.Background(), "114-9733092-9360267")

	require.NoError(t, err)
	assert.Equal(t, "114-9733092-9360267", client.detailOrderID)
	assert.Equal(t, "114-9733092-9360267", order.GetID())
	charges, err := order.(*Order).GetFinalCharges()
	require.NoError(t, err)
	assert.Equal(t, []float64{12.34}, charges)
	assert.True(t, client.cookiesSaved)
}

func TestProvider_GetOrderDetailsPreservesNonFatalTransactionsError(t *testing.T) {
	cause := errors.New("temporary transactions parse error")
	client := &fakeAmazonClient{
		detailOrder: &amazongo.Order{
			ID:    "114-9733092-9360268",
			Date:  time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC),
			Total: 25.00,
		},
		fetchTransactionsErr: cause,
	}
	provider := NewProviderWithClient(nil, nil, client)

	order, err := provider.GetOrderDetails(context.Background(), "114-9733092-9360268")

	require.NoError(t, err)
	require.NotNil(t, order)
	charges, err := order.(*Order).GetFinalCharges()
	assert.Nil(t, charges)
	assert.ErrorIs(t, err, ErrTransactionsUnavailable)
	assert.ErrorIs(t, err, cause)
	assert.NotErrorIs(t, err, ErrPaymentPending)

	// Genuine empty transactions on GetOrderDetails still reports ErrPaymentPending.
	emptyClient := &fakeAmazonClient{
		detailOrder: &amazongo.Order{
			ID:    "114-9733092-9360269",
			Date:  time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC),
			Total: 25.00,
		},
	}
	emptyProvider := NewProviderWithClient(nil, nil, emptyClient)
	emptyOrder, err := emptyProvider.GetOrderDetails(context.Background(), "114-9733092-9360269")
	require.NoError(t, err)
	_, err = emptyOrder.(*Order).GetFinalCharges()
	assert.ErrorIs(t, err, ErrPaymentPending)
	assert.NotErrorIs(t, err, ErrTransactionsUnavailable)
}

func TestProvider_SaveCookiesTreatsPersistenceFailureAsRecoverable(t *testing.T) {
	client := &fakeAmazonClient{saveCookiesErr: errors.New("read-only cookie file")}
	provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

	provider.saveCookies(client)

	assert.True(t, client.cookiesSaved)
}

func TestProvider_HealthCheckUsesAmazonGoClient(t *testing.T) {
	client := &fakeAmazonClient{}
	provider := NewProviderWithClient(nil, nil, client)

	require.NoError(t, provider.HealthCheck(context.Background()))
	assert.True(t, client.healthChecked)
}

func TestProvider_HealthCheckWrapsAuthErrorWithLoginCommand(t *testing.T) {
	client := &fakeAmazonClient{healthErr: errors.New("missing essential cookies")}
	provider := NewProviderWithClient(nil, &ProviderConfig{Profile: "wife"}, client)

	err := provider.HealthCheck(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "amazon auth check failed")
	assert.Contains(t, err.Error(), "itemize amazon setup -account wife")
}

func TestConvertGoTransactionMapsRefundAndPendingStatuses(t *testing.T) {
	refund := convertGoTransaction(&amazongo.Transaction{Amount: 10, Status: "Refunded"})
	pending := convertGoTransaction(&amazongo.Transaction{Amount: 10, Status: "Pending"})
	charge := convertGoTransaction(&amazongo.Transaction{Amount: 10, Status: "Completed"})

	assert.Equal(t, "refund", refund.Type)
	assert.Equal(t, "pending", pending.Type)
	assert.Equal(t, "charge", charge.Type)
}

func TestRefundedOrderDoesNotCountRefundRowsAsCharges(t *testing.T) {
	charged := time.Date(2026, time.September, 28, 0, 0, 0, 0, time.UTC)
	refunded := time.Date(2026, time.October, 3, 0, 0, 0, 0, time.UTC)
	parsed := convertGoOrder(&amazongo.Order{ID: "112-1111111-2222222", Total: 31.24}, []*amazongo.Transaction{
		{Date: refunded, Amount: 31.24, LastFour: "4242", Status: "Completed", IsRefund: true},
		{Date: refunded, Amount: 11.15, Status: "Completed", IsRefund: true},
		{Date: charged, Amount: 31.24, LastFour: "4242", Status: "Completed"},
		{Date: charged, Amount: 11.15, Status: "Completed"},
	})
	require.Len(t, parsed.Transactions, 4)
	assert.Equal(t, "refund", parsed.Transactions[0].Type)
	assert.Equal(t, "refund", parsed.Transactions[1].Type)
	assert.Equal(t, "charge", parsed.Transactions[2].Type)

	order := NewOrder(parsed, nil)
	charges, err := order.GetFinalCharges()
	require.NoError(t, err)
	assert.Equal(t, []float64{31.24}, charges)
	nonBank, err := order.GetNonBankAmount()
	require.NoError(t, err)
	assert.InDelta(t, 11.15, nonBank, 0.001)
	assert.Equal(t, []time.Time{charged}, order.GetFinalChargeDates())
}

func TestConvertGoOrderPreservesItemASINAsSKU(t *testing.T) {
	parsed := convertGoOrder(&amazongo.Order{
		ID:    "112-1111111-3333333",
		Total: 29.99,
		Items: []*amazongo.OrderItem{
			{Name: "USB-C Cable", ASIN: " B0EXAMPLE1 ", Price: 19.99, Quantity: 1},
			{Name: "Adapter", Price: 10.00, Quantity: 1},
		},
	}, nil)

	order := NewOrder(parsed, nil)
	items := order.GetItems()
	require.Len(t, items, 2)
	assert.Equal(t, "B0EXAMPLE1", items[0].GetSKU())
	assert.Empty(t, items[1].GetSKU())
}

func TestLoginCommandUsesExplicitCookieFile(t *testing.T) {
	provider := NewProvider(nil, &ProviderConfig{CookieFile: "/tmp/amazon-cookies.json"})

	assert.Contains(t, provider.loginCommand(), `-cookie-file "/tmp/amazon-cookies.json"`)
	assert.Contains(t, provider.loginCommand(), "itemize amazon setup")
}

func TestProvider_FetchOrdersSurfacesPartialErrors(t *testing.T) {
	t.Run("returns usable orders alongside wrapped PartialErrors", func(t *testing.T) {
		yearErr := errors.New("year 2025 reset")
		detailErr := errors.New("order detail timeout")
		client := &fakeAmazonClient{
			orders: []*amazongo.Order{
				{
					ID:    "111-1111111-1111111",
					Date:  time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
					Total: 19.99,
					Items: []*amazongo.OrderItem{{Name: "Cable", Price: 19.99, Quantity: 1}},
				},
			},
			partialErrors: []error{
				fmt.Errorf("failed to fetch orders for year 2025 (startIndex 0): %w", yearErr),
				fmt.Errorf("order 111-2222222-2222222: %w", detailErr),
				nil,
			},
		}
		provider := NewProviderWithClient(nil, nil, client)

		res, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "111-1111111-1111111", res.Orders[0].GetID())
		require.Len(t, res.PartialErrors, 2)
		assert.ErrorIs(t, res.PartialErrors[0], yearErr)
		assert.Contains(t, res.PartialErrors[0].Error(), "amazon:")
		assert.Contains(t, res.PartialErrors[0].Error(), "year 2025")
		assert.ErrorIs(t, res.PartialErrors[1], detailErr)
		assert.Contains(t, res.PartialErrors[1].Error(), "111-2222222-2222222")
		assert.True(t, client.cookiesSaved)
	})

	t.Run("fails when zero usable orders remain alongside PartialErrors", func(t *testing.T) {
		detailErr := errors.New("detail reset")
		client := &fakeAmazonClient{
			orders:        []*amazongo.Order{nil},
			partialErrors: []error{fmt.Errorf("order 111-2222222-2222222: %w", detailErr)},
		}
		provider := NewProviderWithClient(nil, nil, client)

		res, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		require.Error(t, err)
		assert.ErrorIs(t, err, detailErr)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.False(t, client.cookiesSaved)
	})

	t.Run("fails fast when PartialErrors contains a fatal sentinel error", func(t *testing.T) {
		client := &fakeAmazonClient{
			orders: []*amazongo.Order{
				{ID: "111-1111111-1111111", Total: 10.00},
			},
			partialErrors: []error{
				fmt.Errorf("order 111-2222222-2222222: %w", amazongo.ErrBlocked),
			},
		}
		provider := NewProviderWithClient(nil, nil, client)

		res, err := provider.FetchOrders(context.Background(), providers.FetchOptions{IncludeDetails: true})
		require.Error(t, err)
		assert.ErrorIs(t, err, amazongo.ErrBlocked)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.False(t, client.cookiesSaved)
	})
}

type fakeAmazonClient struct {
	orders                   []*amazongo.Order
	partialErrors            []error
	transactionsByOrderID    map[string][]*amazongo.Transaction
	fetchOrdersErr           error
	onFetchOrders            func()
	fetchTransactionsErr     error
	fetchTransactionsErrByID map[string]error
	onFetchTransactions      func(orderID string)
	fetchOptions             amazongo.FetchOptions
	detailOrderID            string
	detailOrder              *amazongo.Order
	fetchOrderErr            error
	healthChecked            bool
	healthErr                error
	cookiesSaved             bool
	onSaveCookies            func()
	saveCookiesErr           error
	transactionFetches       map[string]int
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func amazonOrdersResponse(req *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`<html><title>Your Orders</title></html>`)),
		Request:    req,
	}
}

func writeAmazonCookieFile(t *testing.T, path string, cookies []*amazongo.Cookie) {
	t.Helper()
	data, err := json.Marshal(amazongo.CookieFile{Cookies: cookies, UpdatedAt: time.Now()})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func (f *fakeAmazonClient) FetchOrdersWithResult(_ context.Context, opts amazongo.FetchOptions) (amazongo.FetchResult, error) {
	f.fetchOptions = opts
	if f.onFetchOrders != nil {
		f.onFetchOrders()
	}
	return amazongo.FetchResult{
		Orders:        f.orders,
		PartialErrors: f.partialErrors,
	}, f.fetchOrdersErr
}

func (f *fakeAmazonClient) FetchOrder(_ context.Context, orderID string) (*amazongo.Order, error) {
	f.detailOrderID = orderID
	return f.detailOrder, f.fetchOrderErr
}

func (f *fakeAmazonClient) SaveCookies() error {
	f.cookiesSaved = true
	if f.onSaveCookies != nil {
		f.onSaveCookies()
	}
	return f.saveCookiesErr
}

func (f *fakeAmazonClient) FetchTransactions(_ context.Context, orderID string) ([]*amazongo.Transaction, error) {
	if f.transactionFetches == nil {
		f.transactionFetches = make(map[string]int)
	}
	f.transactionFetches[orderID]++
	if f.onFetchTransactions != nil {
		f.onFetchTransactions(orderID)
	}
	if err := f.fetchTransactionsErrByID[orderID]; err != nil {
		return nil, err
	}
	if orderID == "failing-order" {
		return nil, errors.New("transactions unavailable")
	}
	if f.fetchTransactionsErr != nil {
		return nil, f.fetchTransactionsErr
	}
	return f.transactionsByOrderID[orderID], nil
}

func (f *fakeAmazonClient) HealthCheck() error {
	f.healthChecked = true
	return f.healthErr
}

func TestProvider_SaveCookiesRespectsDisconnectLeaseAndRemovedFile(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies-default.json")
	writeAmazonCookieFile(t, cookieFile, []*amazongo.Cookie{
		{Name: "session-id", Value: "s", Domain: ".amazon.com", Path: "/"},
	})

	// 1. When a connect/disconnect lease is actively held, saveCookies skips persisting.
	lease, err := connectadapter.AcquireAmazonCookieLease(cookieFile, "disconnect amazon")
	require.NoError(t, err)
	clientBusy := &fakeAmazonClient{}
	providerBusy := NewProviderWithClient(nil, &ProviderConfig{CookieFile: cookieFile}, clientBusy)
	providerBusy.saveCookies(clientBusy)
	assert.False(t, clientBusy.cookiesSaved, "saveCookies must skip when connect/disconnect holds lease")
	lease.Release()

	// 2. When the cookie file still exists and no lease is held, saveCookies persists normally.
	clientOK := &fakeAmazonClient{}
	providerOK := NewProviderWithClient(nil, &ProviderConfig{CookieFile: cookieFile}, clientOK)
	providerOK.saveCookies(clientOK)
	assert.True(t, clientOK.cookiesSaved)

	// 3. After disconnect removes the file, saveCookies must NOT recreate it.
	require.NoError(t, os.Remove(cookieFile))
	clientRemoved := &fakeAmazonClient{}
	providerRemoved := NewProviderWithClient(nil, &ProviderConfig{CookieFile: cookieFile}, clientRemoved)
	providerRemoved.saveCookies(clientRemoved)
	assert.False(t, clientRemoved.cookiesSaved, "saveCookies must not resurrect a cookie snapshot removed by disconnect")
	assert.NoFileExists(t, cookieFile)

	// 4. When connect refreshes the cookie file after getClient loaded the old
	// snapshot, saveCookies must skip overwriting the newer cookies.
	oldCookies := []*amazongo.Cookie{
		{Name: "session-id", Value: "old-session", Domain: ".amazon.com", Path: "/"},
		{Name: "session-token", Value: "old-token", Domain: ".amazon.com", Path: "/"},
		{Name: "ubid-main", Value: "old-ubid", Domain: ".amazon.com", Path: "/"},
		{Name: "at-main", Value: "old-at", Domain: ".amazon.com", Path: "/"},
	}
	newCookies := []*amazongo.Cookie{
		{Name: "session-id", Value: "new-session", Domain: ".amazon.com", Path: "/"},
		{Name: "session-token", Value: "new-token", Domain: ".amazon.com", Path: "/"},
		{Name: "ubid-main", Value: "new-ubid", Domain: ".amazon.com", Path: "/"},
		{Name: "at-main", Value: "new-at", Domain: ".amazon.com", Path: "/"},
	}
	writeAmazonCookieFile(t, cookieFile, oldCookies)
	providerLoaded := NewProvider(nil, &ProviderConfig{CookieFile: cookieFile})
	loadedClient, err := providerLoaded.getClient()
	require.NoError(t, err)

	// Simulate concurrent `itemize connect amazon` replacing cookies.json on disk.
	writeAmazonCookieFile(t, cookieFile, newCookies)
	refreshedBytes, err := os.ReadFile(cookieFile)
	require.NoError(t, err)

	providerLoaded.saveCookies(loadedClient)
	afterBytes, err := os.ReadFile(cookieFile)
	require.NoError(t, err)
	assert.Equal(t, refreshedBytes, afterBytes, "saveCookies must not clobber cookies refreshed on disk since load")

	// 5. When SaveCookies rotates cookies on disk, saveCookies refreshes its
	// recorded digest so a second save succeeds, while a subsequent external
	// edit is skipped.
	providerUnchanged := NewProvider(nil, &ProviderConfig{CookieFile: cookieFile})
	_, err = providerUnchanged.getClient()
	require.NoError(t, err)
	selfRotated := append(append([]*amazongo.Cookie(nil), newCookies...), &amazongo.Cookie{
		Name: "x-main", Value: "rotated-by-save", Domain: ".amazon.com", Path: "/",
	})
	fakeSaved := &fakeAmazonClient{
		onSaveCookies: func() {
			writeAmazonCookieFile(t, cookieFile, selfRotated)
		},
	}
	providerUnchanged.saveCookies(fakeSaved)
	assert.True(t, fakeSaved.cookiesSaved)
	fakeSaved2 := &fakeAmazonClient{}
	providerUnchanged.saveCookies(fakeSaved2)
	assert.True(t, fakeSaved2.cookiesSaved, "second save must succeed after digest is refreshed on first save")

	// External update after save must invalidate the refreshed digest and skip saving.
	writeAmazonCookieFile(t, cookieFile, oldCookies)
	fakeExternal := &fakeAmazonClient{}
	providerUnchanged.saveCookies(fakeExternal)
	assert.False(t, fakeExternal.cookiesSaved, "external edit after refreshed digest must skip saving")

	// 6. Pre-load digest failure (symlinked cookie file) fails closed and skips SaveCookies.
	symDir := t.TempDir()
	realCookie := filepath.Join(symDir, "real.json")
	symCookie := filepath.Join(symDir, "cookies-sym.json")
	writeAmazonCookieFile(t, realCookie, newCookies)
	require.NoError(t, os.Symlink(realCookie, symCookie))
	providerSym := NewProvider(nil, &ProviderConfig{CookieFile: symCookie})
	_, err = providerSym.getClient()
	require.NoError(t, err)
	fakeSym := &fakeAmazonClient{}
	providerSym.saveCookies(fakeSym)
	assert.False(t, fakeSym.cookiesSaved, "pre-load cookieFileDigest failure must skip SaveCookies")

	// 7. Post-save re-hash failure fails closed and skips subsequent SaveCookies.
	rehashCookie := filepath.Join(t.TempDir(), "cookies-rehash.json")
	writeAmazonCookieFile(t, rehashCookie, newCookies)
	providerRehash := NewProvider(nil, &ProviderConfig{CookieFile: rehashCookie})
	_, err = providerRehash.getClient()
	require.NoError(t, err)
	fakeRehash1 := &fakeAmazonClient{
		onSaveCookies: func() {
			// Replace regular file with symlink so post-save cookieFileDigest fails.
			require.NoError(t, os.Remove(rehashCookie))
			require.NoError(t, os.Symlink(realCookie, rehashCookie))
		},
	}
	providerRehash.saveCookies(fakeRehash1)
	assert.True(t, fakeRehash1.cookiesSaved)
	fakeRehash2 := &fakeAmazonClient{}
	providerRehash.saveCookies(fakeRehash2)
	assert.False(t, fakeRehash2.cookiesSaved, "post-save re-hash failure must skip subsequent SaveCookies")
}
