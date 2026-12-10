package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	undosvc "github.com/eshaffer321/itemize/internal/application/undo"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// RunUndoWithConfig wires the real Monarch client and SQLite storage into `itemize undo`.
// It requires a Monarch cookie (for live Monarch lookup/writes) but no LLM API key.
func RunUndoWithConfig(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, in io.Reader, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	parsed, err := parseUndoArgs(args)
	if err != nil {
		return asUsageError(err)
	}
	if parsed.help {
		printUndoUsage(out)
		return nil
	}
	if !parsed.dryRun && !parsed.yes && !isReaderTerminal(in) {
		return fmt.Errorf("undo: stdin is not a terminal; pass -yes to apply without confirmation or -dry-run to preview")
	}

	if !parsed.dryRun {
		lock, err := procguard.TryAcquire(cfg.Storage.DatabasePath, "undo")
		if err != nil {
			return fmt.Errorf("undo: %w", err)
		}
		defer lock.Release()
	}

	store, err := storage.NewStorage(cfg.Storage.DatabasePath)
	if err != nil {
		return fmt.Errorf("initialize storage: %w", err)
	}
	defer func() { _ = store.Close() }()

	monarchClient, err := clients.NewMonarchClient(cfg, logger)
	if err != nil {
		return err
	}

	svc := &undosvc.Service{
		Monarch: clients.NewMonarchAdapter(monarchClient, clients.MonarchAdapterOptions{Logger: logger}),
		Store:   store,
		Logger:  logger,
	}
	return RunUndoCommand(ctx, UndoDeps{Service: svc, Logger: logger}, args, in, out)
}
