package sync

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// MockProvider implements providers.OrderProvider for testing
type MockProvider struct {
	mock.Mock
	returnRecords []amazonprovider.ReturnRecord
	returnErr     error
}

func (m *MockProvider) FetchReturns(context.Context) ([]amazonprovider.ReturnRecord, error) {
	return m.returnRecords, m.returnErr
}

func (m *MockProvider) Name() string {
	args := m.Called()
	return args.String(0)
}

func (m *MockProvider) DisplayName() string {
	args := m.Called()
	return args.String(0)
}

// FetchOrders returns whatever the test registered: a []providers.Order for the
// common case, or a providers.FetchResult to exercise partial failures.
func (m *MockProvider) FetchOrders(ctx context.Context, opts providers.FetchOptions) (providers.FetchResult, error) {
	args := m.Called(ctx, opts)
	switch v := args.Get(0).(type) {
	case nil:
		return providers.FetchResult{}, args.Error(1)
	case providers.FetchResult:
		return v, args.Error(1)
	default:
		return providers.FetchResult{Orders: v.([]providers.Order)}, args.Error(1)
	}
}

func (m *MockProvider) GetOrderDetails(ctx context.Context, orderID string) (providers.Order, error) {
	args := m.Called(ctx, orderID)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(providers.Order), args.Error(1)
}

func (m *MockProvider) SupportsDeliveryTips() bool {
	args := m.Called()
	return args.Bool(0)
}

func (m *MockProvider) SupportsRefunds() bool {
	args := m.Called()
	return args.Bool(0)
}

func (m *MockProvider) SupportsBulkFetch() bool {
	args := m.Called()
	return args.Bool(0)
}

func (m *MockProvider) GetRateLimit() time.Duration {
	args := m.Called()
	return args.Get(0).(time.Duration)
}

func (m *MockProvider) HealthCheck(ctx context.Context) error {
	args := m.Called(ctx)
	return args.Error(0)
}

// MockOrder implements providers.Order for testing
type MockOrder struct {
	mock.Mock
}

func (m *MockOrder) GetID() string {
	args := m.Called()
	return args.String(0)
}

func (m *MockOrder) GetDate() time.Time {
	args := m.Called()
	return args.Get(0).(time.Time)
}

func (m *MockOrder) GetTotal() float64 {
	args := m.Called()
	return args.Get(0).(float64)
}

func (m *MockOrder) GetSubtotal() float64 {
	args := m.Called()
	return args.Get(0).(float64)
}

func (m *MockOrder) GetTax() float64 {
	args := m.Called()
	return args.Get(0).(float64)
}

func (m *MockOrder) GetTip() float64 {
	args := m.Called()
	return args.Get(0).(float64)
}

func (m *MockOrder) GetFees() float64 {
	args := m.Called()
	return args.Get(0).(float64)
}

func (m *MockOrder) GetItems() []providers.OrderItem {
	args := m.Called()
	if args.Get(0) == nil {
		return nil
	}
	return args.Get(0).([]providers.OrderItem)
}

func (m *MockOrder) GetProviderName() string {
	args := m.Called()
	return args.String(0)
}

func (m *MockOrder) GetRawData() interface{} {
	args := m.Called()
	return args.Get(0)
}

// TestOrchestrator_Run_EmptyOrders tests that orchestrator handles empty orders
func TestOrchestrator_Run_EmptyOrders(t *testing.T) {
	// Arrange
	mockProvider := new(MockProvider)
	mockProvider.On("DisplayName").Return("TestProvider")
	mockProvider.On("FetchOrders", mock.Anything, mock.Anything).Return([]providers.Order{}, nil)

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	// We'll need a real storage and clients for now (will mock later)
	// For now, just test the basic structure
	orchestrator := NewOrchestrator(mockProvider, nil, nil, logger)

	opts := Options{
		DryRun:       true,
		LookbackDays: 7,
		MaxOrders:    0,
		Force:        false,
		Verbose:      false,
	}

	// Act
	result, err := orchestrator.Run(context.Background(), opts)

	// Assert
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 0, result.ProcessedCount)
	assert.Equal(t, 0, result.ErrorCount)
	mockProvider.AssertExpectations(t)
}

// TestOrchestrator_Run_FetchOrdersError tests error handling when fetching orders fails
func TestOrchestrator_Run_FetchOrdersError(t *testing.T) {
	// Arrange
	mockProvider := new(MockProvider)
	mockProvider.On("DisplayName").Return("TestProvider")
	expectedErr := errors.New("failed to fetch orders")
	mockProvider.On("FetchOrders", mock.Anything, mock.Anything).Return(nil, expectedErr)

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	orchestrator := NewOrchestrator(mockProvider, nil, nil, logger)

	opts := Options{
		DryRun:       true,
		LookbackDays: 7,
	}

	// Act
	result, err := orchestrator.Run(context.Background(), opts)

	// Assert
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to fetch orders")
	assert.Nil(t, result)
	mockProvider.AssertExpectations(t)
}

// TestNewOrchestrator tests orchestrator creation
func TestNewOrchestrator(t *testing.T) {
	mockProvider := new(MockProvider)
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	orchestrator := NewOrchestrator(mockProvider, nil, nil, logger)

	assert.NotNil(t, orchestrator)
	assert.Equal(t, mockProvider, orchestrator.provider)
	assert.Nil(t, orchestrator.clients)
	assert.Nil(t, orchestrator.storage)
	assert.Equal(t, logger, orchestrator.logger)
}

// TestOrchestrator_fetchOrders tests the order fetching functionality
func TestOrchestrator_fetchOrders(t *testing.T) {
	tests := []struct {
		name         string
		opts         Options
		mockOrders   []providers.Order
		mockErr      error
		expectErr    bool
		expectOrders int
	}{
		{
			name: "successful fetch with default lookback",
			opts: Options{
				LookbackDays: 7,
				MaxOrders:    10,
			},
			mockOrders: []providers.Order{
				&MockOrder{},
			},
			mockErr:      nil,
			expectErr:    false,
			expectOrders: 1,
		},
		{
			name: "successful fetch with 30 day lookback",
			opts: Options{
				LookbackDays: 30,
				MaxOrders:    0,
			},
			mockOrders: []providers.Order{
				&MockOrder{},
				&MockOrder{},
			},
			mockErr:      nil,
			expectErr:    false,
			expectOrders: 2,
		},
		{
			name: "fetch returns error",
			opts: Options{
				LookbackDays: 7,
			},
			mockOrders:   nil,
			mockErr:      errors.New("provider error"),
			expectErr:    true,
			expectOrders: 0,
		},
		{
			name: "fetch returns empty orders",
			opts: Options{
				LookbackDays: 7,
			},
			mockOrders:   []providers.Order{},
			mockErr:      nil,
			expectErr:    false,
			expectOrders: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			var gotOpts providers.FetchOptions
			mockProvider := new(MockProvider)
			mockProvider.On("FetchOrders", mock.Anything, mock.AnythingOfType("providers.FetchOptions")).
				Run(func(args mock.Arguments) {
					gotOpts = args.Get(1).(providers.FetchOptions)
				}).
				Return(tt.mockOrders, tt.mockErr)

			logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
			orchestrator := NewOrchestrator(mockProvider, nil, nil, logger)

			// Act
			before := time.Now()
			fetchResult, err := orchestrator.fetchOrders(context.Background(), tt.opts)
			orders := fetchResult.Orders
			after := time.Now()

			// Assert
			assert.Equal(t, tt.opts.MaxOrders, gotOpts.MaxOrders)
			assert.True(t, gotOpts.IncludeDetails)
			assert.False(t, gotOpts.EndDate.Before(before), "expected EndDate %v >= %v", gotOpts.EndDate, before)
			assert.False(t, gotOpts.EndDate.After(after), "expected EndDate %v <= %v", gotOpts.EndDate, after)
			wantStartMin := before.AddDate(0, 0, -tt.opts.LookbackDays)
			wantStartMax := after.AddDate(0, 0, -tt.opts.LookbackDays)
			assert.False(t, gotOpts.StartDate.Before(wantStartMin), "expected StartDate %v >= %v", gotOpts.StartDate, wantStartMin)
			assert.False(t, gotOpts.StartDate.After(wantStartMax), "expected StartDate %v <= %v", gotOpts.StartDate, wantStartMax)

			if tt.expectErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, tt.mockErr)
				assert.Contains(t, err.Error(), "failed to fetch orders")
				assert.Nil(t, orders)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, orders)
				assert.Len(t, orders, tt.expectOrders)
			}
			mockProvider.AssertExpectations(t)
		})
	}
}

func TestOrchestrator_fetchOrdersUsesDirectLookupForOrderID(t *testing.T) {
	mockProvider := new(MockProvider)
	order := &MockOrder{}
	mockProvider.On("GetOrderDetails", mock.Anything, "112-5922286-2695428").Return(order, nil)
	orchestrator := NewOrchestrator(mockProvider, nil, nil, slog.Default())

	fetchResult, err := orchestrator.fetchOrders(context.Background(), Options{
		LookbackDays: 30,
		OrderID:      "112-5922286-2695428",
	})
	orders := fetchResult.Orders

	require.NoError(t, err)
	assert.Equal(t, []providers.Order{order}, orders)
	mockProvider.AssertNotCalled(t, "FetchOrders", mock.Anything, mock.Anything)
	mockProvider.AssertExpectations(t)
}

func TestOrchestrator_fetchOrdersReturnsDirectLookupError(t *testing.T) {
	mockProvider := new(MockProvider)
	mockProvider.On("GetOrderDetails", mock.Anything, "112-5922286-2695428").
		Return(nil, errors.New("session expired"))
	orchestrator := NewOrchestrator(mockProvider, nil, nil, slog.Default())

	fetchResult, err := orchestrator.fetchOrders(context.Background(), Options{
		LookbackDays: 30,
		OrderID:      "112-5922286-2695428",
	})
	orders := fetchResult.Orders

	require.EqualError(t, err, "failed to fetch order 112-5922286-2695428: session expired")
	assert.Nil(t, orders)
	mockProvider.AssertNotCalled(t, "FetchOrders", mock.Anything, mock.Anything)
	mockProvider.AssertExpectations(t)
}

func TestOrchestrator_fetchOrders_LogsProviderFetch(t *testing.T) {
	mockProvider := new(MockProvider)
	mockProvider.On("DisplayName").Return("Costco")
	mockProvider.On("FetchOrders", mock.Anything, mock.Anything).Return([]providers.Order{
		&mockSimpleOrder{
			id:           "receipt-1",
			date:         time.Date(2026, 7, 7, 0, 0, 0, 0, time.UTC),
			total:        12.34,
			subtotal:     11.00,
			tax:          1.34,
			providerName: "Costco",
		},
	}, nil)

	store := storage.NewMockRepository()
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	orchestrator := NewOrchestrator(mockProvider, nil, store, logger)
	orchestrator.runID = 77

	fetchResult, err := orchestrator.fetchOrders(context.Background(), Options{LookbackDays: 14})
	orders := fetchResult.Orders
	require.NoError(t, err)
	require.Len(t, orders, 1)

	logs, err := store.GetProviderFetchesByRunID(77)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, "Costco", logs[0].Provider)
	assert.Equal(t, "orders", logs[0].FetchType)
	assert.Equal(t, 1, logs[0].OrderCount)
	assert.Contains(t, logs[0].ResponseJSON, "receipt-1")
}

func TestOrchestrator_Run_SetsResultRunID(t *testing.T) {
	mockProvider := new(MockProvider)
	mockProvider.On("DisplayName").Return("Costco")
	mockProvider.On("FetchOrders", mock.Anything, mock.Anything).Return([]providers.Order{}, nil)

	store := storage.NewMockRepository()
	orchestrator := NewOrchestrator(mockProvider, nil, store, slog.New(slog.NewTextHandler(io.Discard, nil)))

	res, err := orchestrator.Run(context.Background(), Options{LookbackDays: 7, DryRun: true})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Greater(t, res.RunID, int64(0))
}
