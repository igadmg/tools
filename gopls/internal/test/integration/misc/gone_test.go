// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package misc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/protocol"
	. "golang.org/x/tools/gopls/internal/test/integration"
)

// goneSource is a .gone file as the editor holds it. Its materialized text
// (goneMaterialized) maps every declaration back to it with a //line
// directive, and adds GetPlayer: generated code, an ecs:"a" accessor, named
// <file>.gone.gen.go at the field it reads (line 6, column 2).
const goneSource = `
-- go.mod --
module mod.com

go 1.22
-- v.gone --
package p

import "os"

type T struct {
	Player int
}

func (t T) Use() int {
	n := t.Player + t.Player
	return n
}

func (t T) Use2() int {
	return t.GetPlayer()
}

var _ = os.Args
-- other.go --
package p

func Other() int { return 0 }
`

const goneMaterialized = `package p

//line %[1]s:3
import "os"
//line %[1]s:5
type T struct {
	Player int
}
//line %[1]s:9
func (t T) Use() int {
	n := t.Player + t.Player
	return n
}
//line %[1]s:14
func (t T) Use2() int {
	return t.GetPlayer()
}
//line %[1]s:18
var _ = os.Args
//line %[1]s.gen.go:6:2
func (t T) GetPlayer() int {
	return t.Player
}
`

// runGone runs f in a workspace with v.gone materialized the way the GONE
// driver does it: a manifest (GONE_OVERLAY) maps the .gone source to a
// virtual zz_gone_materialized_0_v.go of its package, backed by the
// materialized text. Only the in-process mode runs: the separate process
// mode of the runner is Linux-only.
func runGone(t *testing.T, f func(t *testing.T, env *Env)) {
	manifest := filepath.Join(t.TempDir(), "overlay.json")
	t.Setenv("GONE_OVERLAY", manifest)
	WithOptions(Modes(Default)).Run(t, goneSource, func(t *testing.T, env *Env) {
		gonePath := env.Sandbox.Workdir.AbsPath("v.gone")
		virtual := env.Sandbox.Workdir.AbsPath("zz_gone_materialized_0_v.go")
		real := filepath.Join(filepath.Dir(manifest), "v.go")
		if err := os.WriteFile(real, fmt.Appendf(nil, goneMaterialized, gonePath), 0o644); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(map[string]map[string]string{
			"Replace": {virtual: real},
			"Gone":    {gonePath: virtual},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manifest, data, 0o644); err != nil {
			t.Fatal(err)
		}
		// The workspace loaded before the manifest existed: reload it.
		env.WriteWorkspaceFile("go.mod", "module mod.com\n\ngo 1.22\n\n// materialized\n")
		env.AfterChange()
		env.OpenFile("v.gone")
		f(t, env)
	})
}

// TestGoneReloadKeepsPackage guards the reload of an open .gone file. An
// import change in a .go file of its package marks the package for reload;
// gopls then loads the .gone file with a file= query, which go list answers
// with no package for a .gone path (the package lists its virtual file).
// The file lost its package, and every request on it failed with "no
// package metadata" until gopls restarted.
func TestGoneReloadKeepsPackage(t *testing.T) {
	runGone(t, func(t *testing.T, env *Env) {
		use := env.RegexpSearch("v.gone", `t\.(Player) \+`)
		env.Hover(use) // the package is loaded

		env.OpenFile("other.go")
		env.EditBuffer("other.go", protocol.TextEdit{
			Range:   protocol.Range{Start: protocol.Position{Line: 1}, End: protocol.Position{Line: 1}},
			NewText: "\nimport \"os\"\n\nvar _ = os.Args\n",
		})
		// No AfterChange: the diagnostics of other.go would reload the
		// package by other.go first. The editor asks about the .gone file
		// at once, as here.

		if content, _ := env.Hover(use); content == nil || !strings.Contains(content.Value, "Player int") {
			t.Errorf("hover on Player after the reload = %v, want the field", content)
		}
		loc := env.FirstDefinition(use)
		if want := env.RegexpSearch("v.gone", `(Player) int`); loc != want {
			t.Errorf("definition of Player after the reload = %v, want %v", loc, want)
		}
	})
}

// TestGoneSemanticTokens guards the semantic tokens of a .gone file: the
// //line directives of the materialized text are not in the source, and
// were reported as comment tokens as long as the directive on the line
// above each declaration, past the end of that (often empty) line.
func TestGoneSemanticTokens(t *testing.T) {
	runGone(t, func(t *testing.T, env *Env) {
		// SemanticTokensFull fails on a token past the end of its line.
		for _, tok := range env.SemanticTokensFull("v.gone") {
			if tok.TokenType == "comment" {
				t.Errorf("comment token %q in a file without comments", tok.Token)
			}
			if strings.Contains(tok.Token, "\n") {
				t.Errorf("%s token %q spans lines", tok.TokenType, tok.Token)
			}
		}
	})
}

// TestGoneGeneratedRanges guards the ranges of generated code. A use of a
// field in a generated accessor was highlighted as an empty range at the
// field (and a definition in generated code without a position at the start
// of the file); the definition of the accessor itself was an empty range at
// the field, which the editor cannot show.
func TestGoneGeneratedRanges(t *testing.T) {
	runGone(t, func(t *testing.T, env *Env) {
		buf := env.BufferText("v.gone")
		lines := strings.Split(buf, "\n")
		text := func(r protocol.Range) string {
			if r.Start.Line != r.End.Line || int(r.Start.Line) >= len(lines) {
				return ""
			}
			line := lines[r.Start.Line]
			if int(r.End.Character) > len(line) || r.Start.Character > r.End.Character {
				return ""
			}
			return line[r.Start.Character:r.End.Character]
		}

		// Not in a return statement: there gopls also highlights the
		// control flow of the function.
		hl := env.DocumentHighlight(env.RegexpSearch("v.gone", `t\.(Player) \+`))
		if len(hl) != 3 {
			t.Errorf("highlights of Player = %v, want the field and its two uses in Use", hl)
		}
		for _, h := range hl {
			if got := text(h.Range); got != "Player" {
				t.Errorf("highlight %v covers %q, want Player", h.Range, got)
			}
		}

		loc := env.FirstDefinition(env.RegexpSearch("v.gone", `t\.(GetPlayer)\(\)`))
		if want := env.RegexpSearch("v.gone", `(Player) int`); loc != want {
			t.Errorf("definition of the generated GetPlayer = %v (%q), want the field %v", loc.Range, text(loc.Range), want.Range)
		}
	})
}

// goneCachedOutput is a workspace whose package a gets its generator output
// from the driver cache (D98): the manifest adds a/0.gen_x.go to a, backed
// by a file outside the workspace, and b uses what it declares.
const goneCachedOutput = `
-- go.mod --
module mod.com

go 1.22
-- a/a.go --
package a

func A() int { return 0 }
-- b/b.go --
package b

import "mod.com/a"

var X = a.GenA() + a.A()
`

// TestGoneCachedOutput guards the navigation into generator output kept in
// the cache. go list knows the file by its virtual path in the package
// directory, where there is no file: a definition there could not be
// opened. gopls knows it by the file in the cache instead, which the client
// opens, and that file keeps its package when it is reloaded.
func TestGoneCachedOutput(t *testing.T) {
	manifest := filepath.Join(t.TempDir(), "overlay.json")
	t.Setenv("GONE_OVERLAY", manifest)
	real := filepath.Join(t.TempDir(), "out", "mod.com_a", "0.gen_x.go")
	if err := os.MkdirAll(filepath.Dir(real), 0o777); err != nil {
		t.Fatal(err)
	}
	const gen = "// Code generated by gone.ext/x; DO NOT EDIT.\n\npackage a\n\nfunc GenA() int { return A() }\n"
	if err := os.WriteFile(real, []byte(gen), 0o644); err != nil {
		t.Fatal(err)
	}
	WithOptions(Modes(Default)).Run(t, goneCachedOutput, func(t *testing.T, env *Env) {
		virtual := env.Sandbox.Workdir.AbsPath("a/0.gen_x.go")
		data, err := json.Marshal(map[string]map[string]string{
			"Replace": {virtual: real},
			"Build":   {virtual: real},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manifest, data, 0o644); err != nil {
			t.Fatal(err)
		}
		env.WriteWorkspaceFile("go.mod", "module mod.com\n\ngo 1.22\n\n// generated\n")
		env.OpenFile("b/b.go")
		env.AfterChange(NoDiagnostics(ForFile("b/b.go")))

		loc := env.FirstDefinition(env.RegexpSearch("b/b.go", `a\.(GenA)`))
		if got := loc.URI.Path(); !strings.EqualFold(filepath.Clean(got), filepath.Clean(real)) {
			t.Fatalf("definition of GenA in %s, want the file in the cache %s", got, real)
		}
		if lines := strings.Split(gen, "\n"); loc.Range.Start.Line != 4 || lines[4][loc.Range.Start.Character:loc.Range.End.Character] != "GenA" {
			t.Errorf("definition of GenA at %v", loc.Range)
		}

		// The file in the cache, opened, is a file of a.
		buf := filepath.ToSlash(real) // the editor's name of a file outside the workspace
		env.OpenFile(buf)
		use := env.RegexpSearch(buf, `return (A)\(\)`)
		if want := env.RegexpSearch("a/a.go", `func (A)`); env.FirstDefinition(use) != want {
			t.Errorf("definition of A from the file in the cache = %v, want %v", env.FirstDefinition(use), want)
		}
		// A reload of a (an import change in a.go) loads it by its
		// virtual path.
		env.OpenFile("a/a.go")
		env.EditBuffer("a/a.go", protocol.TextEdit{
			Range:   protocol.Range{Start: protocol.Position{Line: 1}, End: protocol.Position{Line: 1}},
			NewText: "\nimport \"os\"\n\nvar _ = os.Args\n",
		})
		if content, _ := env.Hover(use); content == nil || !strings.Contains(content.Value, "func A() int") {
			t.Errorf("hover on A in the file in the cache after a reload = %v", content)
		}
	})
}
