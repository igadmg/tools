// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/types/objectpath"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/cache/xrefs"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
)

// goneGeneratedPackage parses and type-checks a .gone source whose
// materialized text holds a user declaration and a generated one (named
// <file>.gone.gen.go by its //line directive), the way gopls does. The
// package imports q, whose exported Q both declarations call.
func goneGeneratedPackage(t *testing.T, userBody, genBody string) (*Package, *parsego.File, string) {
	t.Helper()
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	src := fmt.Sprintf(`package p

import "q"

//line %[1]s:5
func F() int { %[2]s }
//line %[1]s.gen.go:1
func G() int { %[3]s }
`, gonePath, userBody, genBody)
	uri := protocol.URIFromPath(gonePath)
	fh := &goneFile{uri: uri, content: []byte(src), hash: file.HashOf([]byte(src))}
	fset := token.NewFileSet()
	pgf, err := parseGoImpl(context.Background(), fset, fh, parser.ParseComments|parser.SkipObjectResolution, false)
	if err != nil {
		t.Fatal(err)
	}
	if !pgf.Mapper.IsGone() {
		t.Fatal("parsed .gone file has no .gone mapper")
	}

	qf, err := parser.ParseFile(fset, "q.go", "package q\n\nfunc Q() int { return 0 }\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	q, err := new(types.Config).Check("q", fset, []*ast.File{qf}, nil)
	if err != nil {
		t.Fatal(err)
	}

	var typeErrors []types.Error
	info := &types.Info{Uses: make(map[*ast.Ident]types.Object), Defs: make(map[*ast.Ident]types.Object)}
	cfg := &types.Config{
		Importer: importerFunc(func(path string) (*types.Package, error) { return q, nil }),
		Error:    func(err error) { typeErrors = append(typeErrors, err.(types.Error)) },
	}
	tpkg, _ := cfg.Check("p", fset, []*ast.File{pgf.File}, info)

	pkg := &Package{
		metadata: &metadata.Package{CompiledGoFiles: []protocol.DocumentURI{uri}},
		pkg: &syntaxPackage{
			fset:            fset,
			compiledGoFiles: []*parsego.File{pgf},
			typeErrors:      typeErrors,
			types:           tpkg,
			typesInfo:       info,
		},
	}
	return pkg, pgf, src
}

// TestGoneGeneratedTypeErrors guards diagnostics in generated code: they
// are kept (generated code that does not compile is a real problem), at the
// start of the .gone source, and name the generated declaration.
func TestGoneGeneratedTypeErrors(t *testing.T) {
	pkg, _, _ := goneGeneratedPackage(t, `return q.Q() + ""`, `return q.Q() + ""`)
	diags := typeErrorsToDiagnostics(pkg.pkg, &typeCheckInputs{}, pkg.pkg.typeErrors)
	if len(diags) != 2 {
		t.Fatalf("got %d diagnostics, want 2: %v", len(diags), diags)
	}
	for _, d := range diags {
		gen := strings.Contains(d.Message, "in generated code")
		switch d.Range.Start.Line {
		case 4: // F, .gone line 5
			if gen {
				t.Errorf("user error %q marked as generated", d.Message)
			}
		case 0:
			if !gen || !strings.Contains(d.Message, "func G() int") {
				t.Errorf("generated error %q does not name its declaration", d.Message)
			}
			if d.Range.Start != d.Range.End {
				t.Errorf("generated error range %v, want empty", d.Range)
			}
		default:
			t.Errorf("diagnostic %q at %v, want line 4 (user) or 0 (generated)", d.Message, d.Range)
		}
	}
}

// TestGoneGeneratedXrefs guards the cross-package references index: a use
// in generated code would be reported at the start of the .gone source.
func TestGoneGeneratedXrefs(t *testing.T) {
	pkg, _, _ := goneGeneratedPackage(t, "return q.Q()", "return q.Q()")
	idx := xrefs.NewIndex(new(objectpath.Encoder), pkg.pkg.types, pkg.pkg.typesInfo, pkg.pkg.compiledGoFiles, nil)
	locs := idx.Lookup(pkg.metadata, map[metadata.PackagePath]map[objectpath.Path]struct{}{"q": {"Q": {}}})
	if len(locs) != 1 || locs[0].Range.Start.Line != 4 {
		t.Errorf("references to q.Q = %v, want only the use in F (line 4)", locs)
	}
}

// TestGoneGeneratedPos guards the test analysis findings are filtered by.
func TestGoneGeneratedPos(t *testing.T) {
	pkg, pgf, src := goneGeneratedPackage(t, "return q.Q()", "return q.Q()")
	for s, want := range map[string]bool{"func F": false, "func G": true, "import": false} {
		pos := pgf.Tok.Pos(strings.Index(src, s))
		if got := goneGeneratedPos(pkg, pos); got != want {
			t.Errorf("goneGeneratedPos(%q) = %v, want %v", s, got, want)
		}
	}
}
