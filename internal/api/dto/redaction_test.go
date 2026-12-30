package dto

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	forbiddenSecretFieldNames = map[string]bool{
		"APIKey":        true,
		"AccessToken":   true,
		"RefreshToken":  true,
		"SessionCookie": true,
	}
	forbiddenSecretJSONTags = map[string]bool{
		"api_key":        true,
		"access_token":   true,
		"refresh_token":  true,
		"session_cookie": true,
	}
	credentialsRecordType = reflect.TypeOf(credentials.Record{})
)

// allResponseDTOs enumerates every exported *Response struct in package dto.
// TestResponseDTOsNeverExposeSecrets verifies via AST parsing that this list
// stays complete whenever new *Response structs are added.
var allResponseDTOs = map[string]reflect.Type{
	"AcceptRuleResponse":            reflect.TypeOf(AcceptRuleResponse{}),
	"ActiveSyncsResponse":           reflect.TypeOf(ActiveSyncsResponse{}),
	"AllSyncsResponse":              reflect.TypeOf(AllSyncsResponse{}),
	"ApplySyncProposalResponse":     reflect.TypeOf(ApplySyncProposalResponse{}),
	"AuthFlowResponse":              reflect.TypeOf(AuthFlowResponse{}),
	"AuthStatusResponse":            reflect.TypeOf(AuthStatusResponse{}),
	"CacheClearResponse":            reflect.TypeOf(CacheClearResponse{}),
	"CacheDeleteResponse":           reflect.TypeOf(CacheDeleteResponse{}),
	"CacheEntryResponse":            reflect.TypeOf(CacheEntryResponse{}),
	"CacheListResponse":             reflect.TypeOf(CacheListResponse{}),
	"CacheSuggestRulesResponse":     reflect.TypeOf(CacheSuggestRulesResponse{}),
	"CacheUpsertResponse":           reflect.TypeOf(CacheUpsertResponse{}),
	"CancelAuthFlowResponse":        reflect.TypeOf(CancelAuthFlowResponse{}),
	"CancelConnectFlowResponse":     reflect.TypeOf(CancelConnectFlowResponse{}),
	"CategoryGroupResponse":         reflect.TypeOf(CategoryGroupResponse{}),
	"CategoryItemResponse":          reflect.TypeOf(CategoryItemResponse{}),
	"CategoryListResponse":          reflect.TypeOf(CategoryListResponse{}),
	"CategoryResponse":              reflect.TypeOf(CategoryResponse{}),
	"ChargeResponse":                reflect.TypeOf(ChargeResponse{}),
	"ClearUnmatchedResponse":        reflect.TypeOf(ClearUnmatchedResponse{}),
	"ConnectConnectionResponse":     reflect.TypeOf(ConnectConnectionResponse{}),
	"ConnectFlowResponse":           reflect.TypeOf(ConnectFlowResponse{}),
	"ConnectTargetResponse":         reflect.TypeOf(ConnectTargetResponse{}),
	"ConnectTargetStatusResponse":   reflect.TypeOf(ConnectTargetStatusResponse{}),
	"ConnectTargetsResponse":        reflect.TypeOf(ConnectTargetsResponse{}),
	"DisconnectAuthResponse":        reflect.TypeOf(DisconnectAuthResponse{}),
	"DisconnectConnectResponse":     reflect.TypeOf(DisconnectConnectResponse{}),
	"DismissUnmatchedResponse":      reflect.TypeOf(DismissUnmatchedResponse{}),
	"DoctorCheckResponse":           reflect.TypeOf(DoctorCheckResponse{}),
	"DoctorResponse":                reflect.TypeOf(DoctorResponse{}),
	"DoctorSummaryResponse":         reflect.TypeOf(DoctorSummaryResponse{}),
	"EffectiveBackendResponse":      reflect.TypeOf(EffectiveBackendResponse{}),
	"HealthResponse":                reflect.TypeOf(HealthResponse{}),
	"HouseholdMemberResponse":       reflect.TypeOf(HouseholdMemberResponse{}),
	"HouseholdResponse":             reflect.TypeOf(HouseholdResponse{}),
	"ItemResponse":                  reflect.TypeOf(ItemResponse{}),
	"ItemSearchResponse":            reflect.TypeOf(ItemSearchResponse{}),
	"ItemSearchResultResponse":      reflect.TypeOf(ItemSearchResultResponse{}),
	"LearnResponse":                 reflect.TypeOf(LearnResponse{}),
	"LedgerListResponse":            reflect.TypeOf(LedgerListResponse{}),
	"LedgerResponse":                reflect.TypeOf(LedgerResponse{}),
	"LocalDiscoverResponse":         reflect.TypeOf(LocalDiscoverResponse{}),
	"LocalServerResponse":           reflect.TypeOf(LocalServerResponse{}),
	"MerchantResponse":              reflect.TypeOf(MerchantResponse{}),
	"MessageResponse":               reflect.TypeOf(MessageResponse{}),
	"MultiDeliveryResponse":         reflect.TypeOf(MultiDeliveryResponse{}),
	"MultiSyncResultResponse":       reflect.TypeOf(MultiSyncResultResponse{}),
	"MultiSyncTargetResultResponse": reflect.TypeOf(MultiSyncTargetResultResponse{}),
	"OrderAttemptResponse":          reflect.TypeOf(OrderAttemptResponse{}),
	"OrderDetailResponse":           reflect.TypeOf(OrderDetailResponse{}),
	"OrderListResponse":             reflect.TypeOf(OrderListResponse{}),
	"OrderResponse":                 reflect.TypeOf(OrderResponse{}),
	"OrderTransactionResponse":      reflect.TypeOf(OrderTransactionResponse{}),
	"OwnerClearResponse":            reflect.TypeOf(OwnerClearResponse{}),
	"OwnerMappingResponse":          reflect.TypeOf(OwnerMappingResponse{}),
	"OwnerSetResponse":              reflect.TypeOf(OwnerSetResponse{}),
	"OwnersListResponse":            reflect.TypeOf(OwnersListResponse{}),
	"ProviderStatsResponse":         reflect.TypeOf(ProviderStatsResponse{}),
	"ProviderTargetResponse":        reflect.TypeOf(ProviderTargetResponse{}),
	"ProvidersResponse":             reflect.TypeOf(ProvidersResponse{}),
	"RuleItemResponse":              reflect.TypeOf(RuleItemResponse{}),
	"RulesCountResponse":            reflect.TypeOf(RulesCountResponse{}),
	"RulesListResponse":             reflect.TypeOf(RulesListResponse{}),
	"SaveAPIKeyResponse":            reflect.TypeOf(SaveAPIKeyResponse{}),
	"SelectLocalResponse":           reflect.TypeOf(SelectLocalResponse{}),
	"SetActiveAuthResponse":         reflect.TypeOf(SetActiveAuthResponse{}),
	"SplitResponse":                 reflect.TypeOf(SplitResponse{}),
	"StagedProposalResponse":        reflect.TypeOf(StagedProposalResponse{}),
	"StartAuthResponse":             reflect.TypeOf(StartAuthResponse{}),
	"StartSyncResponse":             reflect.TypeOf(StartSyncResponse{}),
	"StatsResponse":                 reflect.TypeOf(StatsResponse{}),
	"StatusCountsResponse":          reflect.TypeOf(StatusCountsResponse{}),
	"StatusResponse":                reflect.TypeOf(StatusResponse{}),
	"StatusSubsystemsResponse":      reflect.TypeOf(StatusSubsystemsResponse{}),
	"SuggestedRuleResponse":         reflect.TypeOf(SuggestedRuleResponse{}),
	"SyncFetchSummaryResponse":      reflect.TypeOf(SyncFetchSummaryResponse{}),
	"SyncJobResponse":               reflect.TypeOf(SyncJobResponse{}),
	"SyncProgressResponse":          reflect.TypeOf(SyncProgressResponse{}),
	"SyncResultResponse":            reflect.TypeOf(SyncResultResponse{}),
	"SyncRunListResponse":           reflect.TypeOf(SyncRunListResponse{}),
	"SyncRunResponse":               reflect.TypeOf(SyncRunResponse{}),
	"TagResponse":                   reflect.TypeOf(TagResponse{}),
	"TransactionAccountResponse":    reflect.TypeOf(TransactionAccountResponse{}),
	"TransactionDetailResponse":     reflect.TypeOf(TransactionDetailResponse{}),
	"TransactionListResponse":       reflect.TypeOf(TransactionListResponse{}),
	"TransactionResponse":           reflect.TypeOf(TransactionResponse{}),
	"TransactionSplitResponse":      reflect.TypeOf(TransactionSplitResponse{}),
	"UndoActionResponse":            reflect.TypeOf(UndoActionResponse{}),
	"UndoFieldChangeResponse":       reflect.TypeOf(UndoFieldChangeResponse{}),
	"UndoPlanResponse":              reflect.TypeOf(UndoPlanResponse{}),
	"UndoResponse":                  reflect.TypeOf(UndoResponse{}),
	"UndoSnapshotResponse":          reflect.TypeOf(UndoSnapshotResponse{}),
	"UndoSnapshotsResponse":         reflect.TypeOf(UndoSnapshotsResponse{}),
	"UnmatchedListResponse":         reflect.TypeOf(UnmatchedListResponse{}),
}

func TestResponseDTOsNeverExposeSecrets(t *testing.T) {
	t.Run("all exported *Response structs in dto package are registered", func(t *testing.T) {
		fset := token.NewFileSet()
		pkgs, err := parser.ParseDir(fset, ".", func(info fs.FileInfo) bool {
			return !strings.HasSuffix(info.Name(), "_test.go")
		}, 0)
		require.NoError(t, err)
		pkg, ok := pkgs["dto"]
		require.True(t, ok, "expected package dto in current directory")

		discovered := make(map[string]bool)
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.TYPE {
					continue
				}
				for _, spec := range gen.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || !ts.Name.IsExported() || !strings.HasSuffix(ts.Name.Name, "Response") {
						continue
					}
					if _, isStruct := ts.Type.(*ast.StructType); isStruct {
						discovered[ts.Name.Name] = true
					}
				}
			}
		}

		var missing []string
		for name := range discovered {
			if _, ok := allResponseDTOs[name]; !ok {
				missing = append(missing, name)
			}
		}
		sort.Strings(missing)
		assert.Empty(t, missing, "add new *Response structs to allResponseDTOs in redaction_test.go so secret-field scanning covers them")

		var stale []string
		for name := range allResponseDTOs {
			if !discovered[name] {
				stale = append(stale, name)
			}
		}
		sort.Strings(stale)
		assert.Empty(t, stale, "remove deleted *Response structs from allResponseDTOs")
	})

	t.Run("no *Response struct transitively exposes secret fields or credentials.Record", func(t *testing.T) {
		names := make([]string, 0, len(allResponseDTOs))
		for name := range allResponseDTOs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			violations := findSecretFieldViolations(allResponseDTOs[name])
			assert.Empty(t, violations, "response DTO %s exposes forbidden secret fields", name)
		}
	})

	t.Run("detector catches direct, nested, and credentials.Record secret leaks", func(t *testing.T) {
		type leakyDirect struct {
			APIKey string `json:"api_key"`
		}
		type leakyTag struct {
			Secret string `json:"refresh_token"`
		}
		type leakyRecord struct {
			Creds []credentials.Record `json:"creds"`
		}
		type leakyMap struct {
			Items map[string]*struct {
				SessionCookie string `json:"session_cookie"`
			} `json:"items"`
		}
		type safeHidden struct {
			APIKey string `json:"-"`
		}

		assert.NotEmpty(t, findSecretFieldViolations(reflect.TypeOf(leakyDirect{})))
		assert.NotEmpty(t, findSecretFieldViolations(reflect.TypeOf(leakyTag{})))
		assert.NotEmpty(t, findSecretFieldViolations(reflect.TypeOf(leakyRecord{})))
		assert.NotEmpty(t, findSecretFieldViolations(reflect.TypeOf(leakyMap{})))
		assert.Empty(t, findSecretFieldViolations(reflect.TypeOf(safeHidden{})))
	})
}

func findSecretFieldViolations(root reflect.Type) []string {
	var violations []string
	visited := make(map[reflect.Type]bool)
	walkTypeForSecrets(root, root.Name(), visited, &violations)
	return violations
}

func walkTypeForSecrets(t reflect.Type, path string, visited map[reflect.Type]bool, violations *[]string) {
	if t == nil {
		return
	}
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	if t.Kind() == reflect.Map {
		walkTypeForSecrets(t.Key(), path+"[key]", visited, violations)
		walkTypeForSecrets(t.Elem(), path+"[val]", visited, violations)
		return
	}
	if t == credentialsRecordType {
		*violations = append(*violations, fmt.Sprintf("%s embeds credentials.Record", path))
		return
	}
	if t.Kind() != reflect.Struct {
		return
	}
	if visited[t] {
		return
	}
	visited[t] = true
	defer delete(visited, t)

	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		jsonTag := f.Tag.Get("json")
		if jsonTag == "-" {
			continue
		}
		jsonName := strings.Split(jsonTag, ",")[0]
		fieldPath := path + "." + f.Name
		if forbiddenSecretFieldNames[f.Name] || forbiddenSecretJSONTags[strings.ToLower(jsonName)] {
			*violations = append(*violations, fmt.Sprintf("%s (json:%q) exposes forbidden secret field", fieldPath, jsonTag))
		}
		walkTypeForSecrets(f.Type, fieldPath, visited, violations)
	}
}
