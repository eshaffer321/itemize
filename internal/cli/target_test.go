package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	targetgo "github.com/daslicious/target-go"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTargetSessionPath(t *testing.T) {
	t.Setenv("ITEMIZE_TARGET_DIR", "/srv/itemize/target")
	path, err := TargetSessionPath("partner")
	require.NoError(t, err)
	assert.Equal(t, "/srv/itemize/target/session-partner.json", path)

	t.Setenv("ITEMIZE_TARGET_DIR", "")
	t.Setenv("HOME", "/home/someone")
	path, err = TargetSessionPath("")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/home/someone", ".itemize", "target", "session-default.json"), path)

	_, err = TargetSessionPath("a/b")
	assert.Error(t, err)
}

func TestPrintTargetOrdersEmpty(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, PrintTargetOrders(&buf, nil))
	var rows []TargetOrderJSON
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rows))
	assert.Empty(t, rows)
	assert.Equal(t, "[]\n", buf.String())
}

func TestPrintTargetOrdersIncludesItemSKU(t *testing.T) {
	var buf bytes.Buffer
	orders := []providers.Order{
		&stubCostcoSyncOrder{
			id:    "TGT-1",
			date:  time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
			total: 12.99,
			items: []providers.OrderItem{
				stubCostcoSyncItem{name: "Paper Towels", price: 12.99},
			},
		},
	}
	require.NoError(t, PrintTargetOrders(&buf, orders))
	var rows []TargetOrderJSON
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rows))
	require.Len(t, rows, 1)
	require.Len(t, rows[0].Items, 1)
	assert.Equal(t, "SKU-1", rows[0].Items[0].SKU)
}

func cliTestJWT(sub string, exp time.Time) string {
	payload := fmt.Sprintf(`{"sub":%q,"sut":"R","exp":%d}`, sub, exp.Unix())
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".c2ln"
}

// The renewal itself is tested in target-go (TestEnsureFresh); this checks the wiring and the
// error message ("target auth check failed") scripts can match on to tell an expired login apart.
func TestNewTargetProvider(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ITEMIZE_TARGET_DIR", dir)
	cfg := &config.Config{}

	_, err := NewTargetProviderWithLogger(cfg, nil, "partner")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "target auth check failed")

	path := filepath.Join(dir, "session-partner.json")
	valid := &targetgo.Session{Cookie: "accessToken=" + cliTestJWT("1000", time.Now().Add(20*time.Hour)) + "; refreshToken=TGT.old"}
	require.NoError(t, targetgo.SaveSession(path, valid))
	provider, err := NewTargetProviderWithContext(t.Context(), cfg, nil, "partner")
	require.NoError(t, err, "a token good for the run is used without contacting Target")
	assert.Equal(t, "target", provider.Name())
}

func TestListTargetAccountsAndOpenTargetSession(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ITEMIZE_TARGET_DIR", dir)

	accounts, err := ListTargetAccounts()
	require.NoError(t, err)
	assert.Empty(t, accounts)

	hasCreds, detail := HasTargetCredentials("default")
	assert.False(t, hasCreds)
	assert.Contains(t, detail, "session-default.json not found")

	exp := time.Now().Add(-5 * time.Minute) // expired token must NOT sleep or call network in OpenTargetSession
	for _, name := range []string{"wife", "default"} {
		sess := &targetgo.Session{Cookie: "accessToken=" + cliTestJWT("1000", exp) + "; refreshToken=TGT.old"}
		require.NoError(t, targetgo.SaveSession(filepath.Join(dir, "session-"+name+".json"), sess))
	}

	accounts, err = ListTargetAccounts()
	require.NoError(t, err)
	assert.Equal(t, []string{"default", "wife"}, accounts)

	hasCreds, _ = HasTargetCredentials("default")
	assert.True(t, hasCreds)

	client, displayPath, err := OpenTargetSession("default", nil)
	require.NoError(t, err)
	assert.NotNil(t, client)
	assert.Contains(t, displayPath, "session-default.json")
	gotExp, ok := client.Session().AccessTokenExpiry()
	assert.True(t, ok)
	assert.WithinDuration(t, exp, gotExp, time.Second)
}

func TestResolveTargetAccount_ViaConfigHelper(t *testing.T) {
	cfg := &config.Config{}
	assert.Equal(t, "default", config.ResolveDefaultAccount(cfg, "target", ""))
	cfg.Providers.Target.AccountName = "partner"
	assert.Equal(t, "partner", config.ResolveDefaultAccount(cfg, "target", ""))
	assert.Equal(t, "override", config.ResolveDefaultAccount(cfg, "target", "override"))
}
