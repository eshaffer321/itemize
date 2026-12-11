package cli

import (
	"bytes"
	"errors"
	"flag"
	"strings"
	"testing"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
)

func TestUsageEnvironment(t *testing.T) {
	var top, sync bytes.Buffer
	PrintUsage(&top)
	if _, err := ParseSyncFlags("walmart", []string{"-help"}, &sync); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("ParseSyncFlags(-help) error = %v; want ErrHelp", err)
	}
	start := "Environment Variables:\n"
	for name, help := range map[string]string{"top-level": top.String(), "provider": sync.String()} {
		t.Run(name, func(t *testing.T) {
			_, env, ok := strings.Cut(help, "\n"+start)
			if !ok {
				t.Fatal("missing environment variable section")
			}
			global, _, _ := strings.Cut(env, "\n\n")
			for _, line := range strings.Split(global, "\n") {
				if !strings.HasPrefix(strings.TrimSpace(line), "CATEGORIZER_PROVIDER ") {
					continue
				}
				for _, backend := range clients.CategorizerBackendNames() {
					if !strings.Contains(line, "'"+backend+"'") {
						t.Errorf("CATEGORIZER_PROVIDER help omits %q", backend)
					}
				}
				return
			}
			t.Fatal("missing CATEGORIZER_PROVIDER help")
		})
	}
	_, topEnv, _ := strings.Cut(top.String(), "\n"+start)
	topEnv, _, _ = strings.Cut(topEnv, "\nExit Codes:")
	_, syncEnv, _ := strings.Cut(sync.String(), "\n"+start)
	if strings.TrimSpace(topEnv) != strings.TrimSpace(syncEnv) {
		t.Error("top-level and provider environment variable help differ")
	}
}
