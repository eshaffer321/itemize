package clients

import (
	"slices"
	"testing"
)

func TestCategorizerBackendNames(t *testing.T) {
	want := make([]string, 0, len(backendSpecs))
	for _, spec := range backendSpecs {
		want = append(want, spec.Name)
	}

	got := CategorizerBackendNames()
	if !slices.Equal(got, want) {
		t.Fatalf("CategorizerBackendNames() = %q, want %q in registry order", got, want)
	}
	if len(got) == 0 {
		t.Fatal("CategorizerBackendNames() returned no backends")
	}

	got[0] = "changed"
	if next := CategorizerBackendNames(); !slices.Equal(next, want) {
		t.Errorf("CategorizerBackendNames() after changing a previous result = %q, want %q", next, want)
	}
}
