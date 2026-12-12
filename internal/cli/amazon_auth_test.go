package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubAmazonConnectConnector struct {
	gotReq    appconnect.Request
	summary   *appconnect.ConnectionSummary
	connectFn func(ctx context.Context, req appconnect.Request, emit func(state, msg string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error)
}

func (s *stubAmazonConnectConnector) Descriptor() appconnect.TargetDescriptor {
	return appconnect.TargetDescriptor{
		Name:             connectadapter.TargetAmazon,
		DisplayName:      "Amazon",
		SupportsAccounts: true,
	}
}

func (s *stubAmazonConnectConnector) NormalizeAccount(req appconnect.Request) (string, error) {
	if req.Account != "" {
		return req.Account, nil
	}
	return "default", nil
}

func (s *stubAmazonConnectConnector) Status(_ context.Context) (appconnect.TargetStatus, error) {
	return appconnect.TargetStatus{}, nil
}

func (s *stubAmazonConnectConnector) Connect(ctx context.Context, req appconnect.Request, emit func(state, msg string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
	s.gotReq = req
	if s.connectFn != nil {
		return s.connectFn(ctx, req, emit, commit)
	}
	return s.summary, nil
}

func (s *stubAmazonConnectConnector) Disconnect(_ context.Context, _ string) (*appconnect.DisconnectSummary, error) {
	return &appconnect.DisconnectSummary{Target: connectadapter.TargetAmazon}, nil
}

func TestRunAmazonSetup_DelegatesToConnectServiceAndWarnsOnDeprecatedPlaywrightRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	stub := &stubAmazonConnectConnector{
		summary: &appconnect.ConnectionSummary{
			Target:          connectadapter.TargetAmazon,
			Account:         "wife",
			StorageBackend:  "file",
			StorageLocation: filepath.Join(home, ".amazon-go", "cookies-wife.json"),
			Details: map[string]any{
				"cookies": 18,
				"title":   "Your Orders",
			},
		},
	}
	svc := appconnect.NewService(nil)
	svc.Register(stub)

	var out, errOut bytes.Buffer
	err := RunAmazonSetup(t.Context(), &config.Config{}, AmazonImportOptions{
		Account:        "wife",
		PlaywrightRoot: "/legacy/playwright",
		SkipAuthCheck:  true,
		Out:            &out,
		ErrOut:         &errOut,
		ConnectService: svc,
	})
	require.NoError(t, err)
	assert.Equal(t, "wife", stub.gotReq.Account)
	assert.Equal(t, filepath.Join(home, ".itemize", "amazon", "wife"), stub.gotReq.ProfileDir)
	assert.True(t, stub.gotReq.SkipValidation)
	assert.Contains(t, errOut.String(), "-playwright-root is deprecated")
	assert.Contains(t, out.String(), "Imported 18 Amazon cookies")
	assert.Contains(t, out.String(), "Setup complete.")
}

func TestRunAmazonBrowserProfileImport_ForwardsFlagsAndFormatsAuthCheckError(t *testing.T) {
	t.Run("requires profile dir", func(t *testing.T) {
		err := RunAmazonBrowserProfileImport(t.Context(), &config.Config{}, AmazonImportOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "-import-browser-profile requires a profile directory")
	})

	t.Run("forwards cookie-file, headless, and formats AmazonAuthCheckError", func(t *testing.T) {
		stub := &stubAmazonConnectConnector{
			connectFn: func(_ context.Context, _ appconnect.Request, _ func(state, msg string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
				return nil, &connectadapter.AmazonAuthCheckError{Err: errors.New("missing essential cookies")}
			},
		}
		svc := appconnect.NewService(nil)
		svc.Register(stub)

		cookieFile := filepath.Join(t.TempDir(), "amz.json")
		var out, errOut bytes.Buffer
		err := RunAmazonBrowserProfileImport(t.Context(), &config.Config{}, AmazonImportOptions{
			ProfileDir:     t.TempDir(),
			Account:        "default",
			CookieFile:     cookieFile,
			Headless:       true,
			Out:            &out,
			ErrOut:         &errOut,
			ConnectService: svc,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "auth check failed: missing essential cookies")
		assert.Equal(t, cookieFile, stub.gotReq.CookieFile)
		assert.True(t, stub.gotReq.Headless)
	})
}
