// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package protocol_test

import (
	"bytes"
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/gopls/internal/protocol"
)

// goneMaterialized parses materialized Go text the way gopls does for a
// .gone source: under the .gone path, so the //line directives that name it
// resolve to the same file.
func goneMaterialized(t *testing.T, gonePath, src string) (*protocol.Mapper, *token.File) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, gonePath, src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	tf := fset.File(f.Pos())
	m := protocol.NewMapper(protocol.URIFromPath(gonePath), []byte(src))
	m.SetGoneFile(tf)
	return m, tf
}

// TestGoneGeneratedPositions guards the outgoing mapping of positions in
// declarations the toolchain generated. The materializer names them
// <file>.gone.gen.go, a file the client does not have; their lines must not
// be reported as lines of the .gone source.
func TestGoneGeneratedPositions(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	src := fmt.Sprintf(`package p

//line %[1]s:3
func F() {}
//line %[1]s.gen.go:1
func (Id) GetX() int {
	return 0
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, src)

	pos, err := m.OffsetPosition(strings.Index(src, "F()"))
	if err != nil {
		t.Fatal(err)
	}
	if pos.Line != 2 || pos.Character != 5 { // .gone 3:6
		t.Errorf("OffsetPosition(F) = %d:%d, want 2:5", pos.Line, pos.Character)
	}

	// Both the generated declaration and its body have no counterpart in
	// the .gone source: they are anchored at its start, not spread over
	// unrelated source lines.
	for _, s := range []string{"GetX", "return 0"} {
		pos, err := m.OffsetPosition(strings.Index(src, s))
		if err != nil {
			t.Fatal(err)
		}
		if pos != (protocol.Position{}) {
			t.Errorf("OffsetPosition(%q) = %d:%d, want 0:0", s, pos.Line, pos.Character)
		}
	}

	// Callers that enumerate positions skip generated code by asking.
	for s, want := range map[string]bool{"F()": false, "GetX": true, "return 0": true, "package": false} {
		if got := m.GoneGenerated(strings.Index(src, s)); got != want {
			t.Errorf("GoneGenerated(%q) = %v, want %v", s, got, want)
		}
	}

	// A range with one end in generated code collapses onto its user end,
	// whichever end that is: it neither ends before it starts nor runs
	// from the top of the file.
	fPos := protocol.Position{Line: 2, Character: 5}
	rng, err := m.OffsetRange(strings.Index(src, "F()"), strings.Index(src, "return 0"))
	if err != nil {
		t.Fatal(err)
	}
	if rng.Start != fPos || rng.End != fPos {
		t.Errorf("OffsetRange(F..return) = %v, want empty at %v", rng, fPos)
	}

	// The reverse: generated code that precedes user code.
	src2 := fmt.Sprintf(`package p

//line %[1]s.gen.go:1
func (Id) GetX() int { return 0 }
//line %[1]s:3
func F() {}
`, gonePath)
	m2, _ := goneMaterialized(t, gonePath, src2)
	rng, err = m2.OffsetRange(strings.Index(src2, "GetX"), strings.Index(src2, "F()"))
	if err != nil {
		t.Fatal(err)
	}
	if rng.Start != fPos || rng.End != fPos {
		t.Errorf("OffsetRange(GetX..F) = %v, want empty at %v", rng, fPos)
	}
}

// TestSameGoneFile guards the comparison of //line file names with the
// client's URI: the toolchain writes the name as the compiler saw it.
func TestSameGoneFile(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	uri := protocol.URIFromPath(gonePath)
	same := []string{gonePath, filepath.ToSlash(gonePath), filepath.Join(filepath.Dir(gonePath), ".", "x.gone")}
	if runtime.GOOS == "windows" {
		same = append(same, strings.ToUpper(gonePath), strings.ToLower(filepath.ToSlash(gonePath)))
	}
	for _, name := range same {
		if !protocol.SameGoneFile(name, uri) {
			t.Errorf("SameGoneFile(%q, %s) = false, want true", name, uri)
		}
	}
	for _, name := range []string{"", gonePath + ".gen.go", filepath.Join(filepath.Dir(gonePath), "y.gone")} {
		if protocol.SameGoneFile(name, uri) {
			t.Errorf("SameGoneFile(%q, %s) = true, want false", name, uri)
		}
	}
	// The matcher caches its last answer; alternating names must not
	// confuse it.
	mt := protocol.NewGoneFileMatcher(uri)
	for range 3 {
		if !mt.Match(filepath.ToSlash(gonePath)) || mt.Match(gonePath+".gen.go") {
			t.Fatal("GoneFileMatcher: wrong answer for alternating names")
		}
	}
}

// TestGoneTokenOffsetSkipsGenerated guards the incoming mapping: an
// identifier under the client's cursor must resolve to user code, even when
// generated code holds the same identifier on a line with the same number of
// its own (.gone.gen.go) file.
func TestGoneTokenOffsetSkipsGenerated(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\nfunc G(i Id) int { return i.GetX() }\n"
	src := fmt.Sprintf(`package p

//line %[1]s.gen.go:1
func (Id) a() {}
func (Id) b() {}
func (Id) GetX() int { return 0 }
//line %[1]s:3
func G(i Id) int { return i.GetX() }
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, src)
	m.SetGoneSource([]byte(gone))

	char := strings.Index(gone[strings.Index(gone, "func G"):], "GetX")
	off, err := m.PositionOffset(protocol.Position{Line: 2, Character: uint32(char)})
	if err != nil {
		t.Fatal(err)
	}
	if want := bytes.LastIndex([]byte(src), []byte("GetX")); off != want {
		t.Errorf("PositionOffset(GetX) = %d (%q), want %d, the call in G", off, src[off:off+4], want)
	}
}

// TestGoneMapperConcurrent guards the registry of .gone line maps and
// sources against concurrent use: files are parsed and edited in parallel
// while mappers are created. Run with -race where available; without it the
// runtime still catches most concurrent map accesses.
func TestGoneMapperConcurrent(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	src := fmt.Sprintf("package p\n\n//line %s:3\nfunc F() {}\n", gonePath)
	_, tf := goneMaterialized(t, gonePath, src)
	uri := protocol.URIFromPath(gonePath)
	// The file is parsed before the client opens it: its line maps exist,
	// its source does not, so NewMapper falls back to the source registry
	// while other files are opened and edited.
	protocol.SetGoneLines(uri, tf, map[uint32]uint32{2: 3}, map[uint32]uint32{3: 2})

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := range 5000 {
				other := protocol.URIFromPath(filepath.Join(filepath.Dir(gonePath), fmt.Sprintf("w%d_%d.gone", w, i)))
				protocol.SetGoneSource(other, []byte("package p\n"))
				protocol.SetGoneLines(other, tf, nil, nil)
			}
		}()
		go func() {
			defer wg.Done()
			for range 5000 {
				m := protocol.NewMapper(uri, []byte(src))
				if !m.IsGone() {
					t.Error("NewMapper: not a .gone mapper")
					return
				}
				if _, err := m.PositionOffset(protocol.Position{Line: 2}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestGoneGeneratedOrigin guards the outgoing mapping of generated code
// whose directive records the entity it was generated for
// (//line x.gone.gen.go:L:C): every position in the declaration, on any of
// its lines, leads to that entity, which is where definition then goes.
func TestGoneGeneratedOrigin(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	src := fmt.Sprintf(`package p

//line %[1]s:3
type Id struct{ X int }
//line %[1]s.gen.go:3:6
func (id Id) GetX() int {
	return id.X
}
//line %[1]s.gen.go:9:2
func (id Id) SetX(x int) {}
//line %[1]s:4
func F() {}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, src)

	for s, want := range map[string]protocol.Position{
		"GetX":        {Line: 2, Character: 5}, // the entity, .gone 3:6
		"return id.X": {Line: 2, Character: 5}, // a later line of the same declaration
		"SetX":        {Line: 8, Character: 1}, // the next generated declaration has its own
		"F()":         {Line: 3, Character: 5}, // user code is unaffected
	} {
		pos, err := m.OffsetPosition(strings.Index(src, s))
		if err != nil {
			t.Fatal(err)
		}
		if pos != want {
			t.Errorf("OffsetPosition(%q) = %d:%d, want %d:%d", s, pos.Line, pos.Character, want.Line, want.Character)
		}
	}

	// The location definition reports for GetX: an empty range at the entity.
	start := strings.Index(src, "GetX")
	rng, err := m.OffsetRange(start, start+len("GetX"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (protocol.Position{Line: 2, Character: 5}); rng.Start != want || rng.End != want {
		t.Errorf("OffsetRange(GetX) = %v, want empty at %v", rng, want)
	}
	if !m.GoneGenerated(start) {
		t.Error("GoneGenerated(GetX) = false: callers that enumerate positions would pile it on the entity")
	}
}
