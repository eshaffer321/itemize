package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	learnsvc "github.com/eshaffer321/itemize/internal/application/learn"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// RunLearnWithConfig wires the real Monarch client, storage and config rules
// into `itemize learn`. It needs a Monarch cookie but no LLM API key.
func RunLearnWithConfig(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, in io.Reader, out io.Writer) error {
	store, err := storage.NewStorage(cfg.Storage.DatabasePath)
	if err != nil {
		return fmt.Errorf("initialize storage: %w", err)
	}
	defer func() { _ = store.Close() }()

	monarchClient, err := clients.NewMonarchClient(cfg, logger)
	if err != nil {
		return err
	}
	svc, err := learnsvc.NewService(monarchClient, store, cfg, logger)
	if err != nil {
		return err
	}
	return RunLearnCommand(ctx, LearnDeps{Service: svc, Logger: logger}, args, in, out)
}
