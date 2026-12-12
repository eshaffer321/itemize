package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// AmazonImportOptions controls Amazon browser-profile cookie import and transitional `amazon setup`.
type AmazonImportOptions struct {
	ProfileDir     string
	Account        string
	CookieFile     string
	PlaywrightRoot string
	Headless       bool
	SkipAuthCheck  bool
	Out            io.Writer
	ErrOut         io.Writer
	ConnectService *appconnect.Service
}

// PrepareAmazonSetup creates the persistent browser profile used for an Amazon account.
func PrepareAmazonSetup(account string) (string, error) {
	return connectadapter.PrepareAmazonProfile(account)
}

// RunAmazonSetup is the transitional alias for `itemize connect amazon -account <name>`.
func RunAmazonSetup(ctx context.Context, cfg *config.Config, opts AmazonImportOptions) error {
	profileDir, err := PrepareAmazonSetup(opts.Account)
	if err != nil {
		return err
	}
	opts.ProfileDir = profileDir
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.ErrOut == nil {
		opts.ErrOut = os.Stderr
	}
	if _, err := fmt.Fprintf(opts.Out, "Amazon setup for account %q.\nOpening Chromium; sign in to Amazon when prompted. Itemize will continue after Your Orders loads.\nBrowser profile: %s\n\n", opts.Account, profileDir); err != nil {
		return fmt.Errorf("failed to write setup instructions: %w", err)
	}
	if err := RunAmazonBrowserProfileImport(ctx, cfg, opts); err != nil {
		return err
	}
	_, err = fmt.Fprintf(opts.Out, "\nSetup complete. Test safely with:\n  itemize amazon -account %s -dry-run -days 14 -max 1\nTo assign a Monarch owner:\n  itemize owners set amazon:%s\n", opts.Account, opts.Account)
	return err
}

// RunAmazonBrowserProfileImport delegates Amazon browser-profile cookie import to connect.Service.
func RunAmazonBrowserProfileImport(ctx context.Context, cfg *config.Config, opts AmazonImportOptions) error {
	if strings.TrimSpace(opts.ProfileDir) == "" {
		return errors.New("-import-browser-profile requires a profile directory")
	}
	if cfg != nil && opts.CookieFile == "" && strings.TrimSpace(opts.Account) == "" {
		opts.CookieFile = cfg.Providers.Amazon.CookieFile
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.ErrOut == nil {
		opts.ErrOut = os.Stderr
	}
	if strings.TrimSpace(opts.PlaywrightRoot) != "" {
		_, _ = fmt.Fprintln(opts.ErrOut, "Warning: -playwright-root is deprecated and ignored (itemize now uses your installed Chromium browser directly; this flag will be removed in a future release).")
	}

	svc := opts.ConnectService
	ownsService := svc == nil
	if svc == nil {
		svc = appconnect.NewService(nil)
		svc.Register(connectadapter.NewAmazonConnector(cfg, nil))
	}

	var startedFlowID string
	sigCtx, cleanup := withConnectSignals(ctx, svc, ownsService, &startedFlowID)
	defer cleanup()

	snap, err := svc.Start(sigCtx, appconnect.Request{
		Target:         connectadapter.TargetAmazon,
		Account:        strings.TrimSpace(opts.Account),
		ProfileDir:     opts.ProfileDir,
		CookieFile:     opts.CookieFile,
		Headless:       opts.Headless,
		SkipValidation: opts.SkipAuthCheck,
	})
	if err != nil {
		return err
	}
	startedFlowID = snap.ID
	summary, err := svc.Wait(sigCtx, snap.ID)
	if err != nil {
		var authErr *connectadapter.AmazonAuthCheckError
		if errors.As(err, &authErr) {
			return fmt.Errorf("exported Amazon cookies from %q, but auth check failed: %w", opts.ProfileDir, authErr.Err)
		}
		return err
	}

	destination := opts.CookieFile
	if destination == "" && opts.Account != "" {
		destination = "account " + opts.Account
	}
	if destination == "" {
		destination = "the default Amazon account"
	}
	cookieCount, _ := summary.Details["cookies"].(int)
	title, _ := summary.Details["title"].(string)
	if _, err := fmt.Fprintf(opts.Out, "Imported %d Amazon cookies from %q (%s) into %s.\n", cookieCount, opts.ProfileDir, title, destination); err != nil {
		return fmt.Errorf("failed to write import result: %w", err)
	}
	if !opts.SkipAuthCheck {
		if _, err := fmt.Fprintln(opts.Out, "Auth check passed."); err != nil {
			return fmt.Errorf("failed to write auth check result: %w", err)
		}
	}
	return nil
}
