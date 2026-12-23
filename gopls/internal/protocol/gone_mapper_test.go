// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package protocol_test

import (
	"bytes"
	"fmt"
	"go/parser"
	"go/token"
	"os"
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

	pos, err := m.OffsetPosition(goneCodeIndex(src, "F()", 0))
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
		pos, err := m.OffsetPosition(goneCodeIndex(src, s, 0))
		if err != nil {
			t.Fatal(err)
		}
		if pos != (protocol.Position{}) {
			t.Errorf("OffsetPosition(%q) = %d:%d, want 0:0", s, pos.Line, pos.Character)
		}
	}

	// Callers that enumerate positions skip generated code by asking.
	for s, want := range map[string]bool{"F()": false, "GetX": true, "return 0": true, "package": false} {
		if got := m.GoneGenerated(goneCodeIndex(src, s, 0)); got != want {
			t.Errorf("GoneGenerated(%q) = %v, want %v", s, got, want)
		}
	}

	// A range with one end in generated code collapses onto its user end,
	// whichever end that is: it neither ends before it starts nor runs
	// from the top of the file.
	fPos := protocol.Position{Line: 2, Character: 5}
	rng, err := m.OffsetRange(goneCodeIndex(src, "F()", 0), goneCodeIndex(src, "return 0", 0))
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
	rng, err = m2.OffsetRange(goneCodeIndex(src2, "GetX", 0), goneCodeIndex(src2, "F()", 0))
	if err != nil {
		t.Fatal(err)
	}
	if rng.Start != fPos || rng.End != fPos {
		t.Errorf("OffsetRange(GetX..F) = %v, want empty at %v", rng, fPos)
	}
}

// TestGonePositionInsideDeclaration guards the outgoing mapping inside a
// multi-line declaration. The printer drops blank lines and comments, so
// line arithmetic from the //line directive lands above the field that was
// asked for. The identifier the offset lies in finds the field itself.
func TestGonePositionInsideDeclaration(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"type System struct {\n" +
		"\tMeta int\n\n" +
		"\tcfg int\n" +
		"\tEntity int\n\n" +
		"\tOther int\n" +
		"}\n\n" +
		"func (s *System) Use() {\n" +
		"\t_ = s.Entity\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
type System struct {
	Meta int
	cfg int
	Entity int
	Other int
}
//line %[1]s:12
func (s *System) Use() {
	_ = s.Entity
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	for _, tc := range []struct {
		name string
		off  int
		want protocol.Position
	}{
		{"System", goneCodeIndex(mat, "System struct", 0), protocol.Position{Line: 2, Character: 5}},           // .gone 3:6, declaration line
		{"Entity", goneCodeIndex(mat, "Entity int", 0), protocol.Position{Line: 6, Character: 1}},              // .gone 7:2
		{"Other", goneCodeIndex(mat, "Other int", 0), protocol.Position{Line: 8, Character: 1}},                // .gone 9:2
		{"s.Entity", goneCodeIndex(mat, "s.Entity", 0) + len("s."), protocol.Position{Line: 12, Character: 7}}, // .gone 13:8
	} {
		pos, err := m.OffsetPosition(tc.off)
		if err != nil {
			t.Fatal(err)
		}
		if pos != tc.want {
			t.Errorf("OffsetPosition(%s) = %d:%d, want %d:%d", tc.name, pos.Line, pos.Character, tc.want.Line, tc.want.Character)
		}
	}

	// Definition returns the range of the field name: its end is the offset
	// just after the identifier.
	start := goneCodeIndex(mat, "Entity int", 0)
	rng, err := m.OffsetRange(start, start+len("Entity"))
	if err != nil {
		t.Fatal(err)
	}
	want := protocol.Range{
		Start: protocol.Position{Line: 6, Character: 1},
		End:   protocol.Position{Line: 6, Character: 7},
	}
	if rng != want {
		t.Errorf("OffsetRange(Entity) = %v, want %v", rng, want)
	}
}

// TestGonePositionStaysInDeclaration guards the choice between equally
// printed fields of different structs. The line arithmetic guess lands
// nearer the first struct; the identifier belongs to the declaration
// between its //line directive and the next one.
func TestGonePositionStaysInDeclaration(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"type A struct {\n" +
		"\tValue int\n" +
		"}\n\n" +
		"type B struct {\n" +
		strings.Repeat("\n", 10) +
		"\tValue int\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
type A struct {
	Value int
}
//line %[1]s:7
type B struct {
	Value int
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	pos, err := m.OffsetPosition(goneCodeLastIndex(mat, "Value int"))
	if err != nil {
		t.Fatal(err)
	}
	want := protocol.Position{Line: 17, Character: 1} // .gone 18:2, B's field
	if pos != want {
		t.Errorf("OffsetPosition(B.Value) = %d:%d, want %d:%d", pos.Line, pos.Character, want.Line, want.Character)
	}
}

// TestGoneMappingFromContent guards the mapper made from the materialized
// content alone: a definition in another package resolves its target through
// export data, so no parsego.Parse registered line maps for that file. The
// mapper must learn them from the //line directives in the content, and find
// the source on disk since the file is not open in an editor.
func TestGoneMappingFromContent(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"type System struct {\n" +
		"\tMeta int\n\n" +
		"\tcfg int\n" +
		"\tEntity int\n\n" +
		"\tOther int\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
type System struct {
	Meta int
	cfg int
	Entity int
	Other int
}
`, gonePath)
	if err := os.WriteFile(gonePath, []byte(gone), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := protocol.URIFromPath(gonePath)
	m := protocol.NewMapper(uri, []byte(mat))

	start := goneCodeIndex(mat, "Entity int", 0)
	rng, err := m.OffsetRange(start, start+len("Entity"))
	if err != nil {
		t.Fatal(err)
	}
	want := protocol.Range{
		Start: protocol.Position{Line: 6, Character: 1},
		End:   protocol.Position{Line: 6, Character: 7},
	}
	if rng != want {
		t.Errorf("OffsetRange(Entity) = %v, want %v", rng, want)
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
		pos, err := m.OffsetPosition(goneCodeIndex(src, s, 0))
		if err != nil {
			t.Fatal(err)
		}
		if pos != want {
			t.Errorf("OffsetPosition(%q) = %d:%d, want %d:%d", s, pos.Line, pos.Character, want.Line, want.Character)
		}
	}

	// The location definition reports for GetX: an empty range at the entity.
	start := goneCodeIndex(src, "GetX", 0)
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

// TestGoneAlignmentThroughReformatting guards the outgoing mapping when the
// materializer joins a multi-line expression into one printed line. Line
// arithmetic guesses a source line near the function signature; the token
// alignment lands on the statement's own line (a hover or reference range
// there was mapped to the signature before).
func TestGoneAlignmentThroughReformatting(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"func f() (small, big []int) {\n" +
		"\tsmall = []int{\n" +
		"\t\t1, 2, 3, 4, 5, 6,\n" +
		"\t}\n" +
		"\tbig = []int{\n" +
		"\t\t7, 8, 9, 10, 11, 12,\n" +
		"\t}\n" +
		"\t_ = big\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
func f() (small, big []int) {
	small = []int{1, 2, 3, 4, 5, 6}
	big = []int{7, 8, 9, 10, 11, 12}
	_ = big
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	// The second `big` in the materialized text is the declaration's own
	// line (.gone 7), not the result parameter on .gone 3.
	off := goneCodeIndex(mat, "big = []int", 0)
	pos, err := m.OffsetPosition(off)
	if err != nil {
		t.Fatal(err)
	}
	if want := (protocol.Position{Line: 6, Character: 1}); pos != want {
		t.Errorf("OffsetPosition(big = ...) = %d:%d, want %d:%d", pos.Line, pos.Character, want.Line, want.Character)
	}

	// The end of the printed statement is the closing brace on .gone 9.
	end := off + len("big = []int{7, 8, 9, 10, 11, 12}")
	pos, err = m.OffsetPosition(end)
	if err != nil {
		t.Fatal(err)
	}
	if want := (protocol.Position{Line: 8, Character: 2}); pos != want {
		t.Errorf("OffsetPosition(end big = ...) = %d:%d, want %d:%d", pos.Line, pos.Character, want.Line, want.Character)
	}
	rng, err := m.OffsetRange(off, end)
	if err != nil {
		t.Fatal(err)
	}
	if want := (protocol.Range{Start: protocol.Position{Line: 6, Character: 1}, End: protocol.Position{Line: 8, Character: 2}}); rng != want {
		t.Errorf("OffsetRange(big = ...) = %v, want %v", rng, want)
	}
}

// TestGoneAlignmentGeneratedFields guards that fields the lowering adds to an
// entity (ecs.MetaTag, ecs.Archetype) get no source line, while the user's
// field after them keeps its own line. The document symbol tests then drop
// the generated children (their range would not contain selectionRange).
func TestGoneAlignmentGeneratedFields(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"type T entity {\n" +
		"\n" +
		"\tF *int\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
type T struct {
	ecs.MetaTag `+"`ecs:\"archetype\"`"+`
	ecs.Archetype
	F *int
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	meta := goneCodeIndex(mat, "MetaTag", 0)
	if !m.GoneGenerated(meta) {
		t.Error("GoneGenerated(MetaTag) = false, want true: lowering generated the field")
	}
	arch := goneCodeIndex(mat, "Archetype", 0)
	if !m.GoneGenerated(arch) {
		t.Error("GoneGenerated(Archetype) = false, want true: lowering generated the field")
	}
	f := goneCodeIndex(mat, "F *int", 0)
	if m.GoneGenerated(f) {
		t.Error("GoneGenerated(F) = true, want false: F is the user's field")
	}
	pos, err := m.OffsetPosition(f)
	if err != nil {
		t.Fatal(err)
	}
	if want := (protocol.Position{Line: 4, Character: 1}); pos != want {
		t.Errorf("OffsetPosition(F) = %d:%d, want %d:%d", pos.Line, pos.Character, want.Line, want.Character)
	}
}
