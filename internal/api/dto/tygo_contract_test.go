package dto

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestDTOAnonymousEmbedsCarryTygoExtendsTag guards against tygo emitting nested
// properties for anonymous Go struct embeds that encoding/json flattens at the
// top level. Every anonymous embed in package dto must carry `tstype:",extends"`
// unless explicitly given a JSON field name or skipped with `json:"-"`.
func TestDTOAnonymousEmbedsCarryTygoExtendsTag(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read dto package dir: %v", err)
	}

	fset := token.NewFileSet()
	checkedEmbeds := 0

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				for _, field := range st.Fields.List {
					if len(field.Names) != 0 {
						continue
					}
					var rawTag string
					if field.Tag != nil {
						rawTag = strings.Trim(field.Tag.Value, "`")
					}
					tag := reflect.StructTag(rawTag)
					jsonName, _, _ := strings.Cut(tag.Get("json"), ",")
					if jsonName != "" {
						continue
					}
					checkedEmbeds++
					tsOpts := strings.Split(tag.Get("tstype"), ",")
					if !slices.Contains(tsOpts[1:], "extends") {
						pos := fset.Position(field.Pos())
						t.Errorf("%s:%d: anonymous embed in %s must have `tstype:\",extends\"` so tygo flattens JSON fields",
							pos.Filename, pos.Line, ts.Name.Name)
					}
				}
			}
		}
	}

	if checkedEmbeds == 0 {
		t.Fatal("expected at least one anonymous DTO embed to be checked")
	}
}
