// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package protocol_test

import (
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/protocol"
)

// goneCodeIndex returns the byte offset of the n-th (0-based) occurrence of
// s in mat outside its //line directives. A directive carries the absolute
// path of the temporary source, whose name comes from TMPDIR: it may contain
// "x", "b" or any other text the test searches for in the code.
func goneCodeIndex(mat, s string, n int) int {
	for off := 0; off < len(mat); {
		j := strings.Index(mat[off:], s)
		if j < 0 {
			return -1
		}
		j += off
		lineStart := strings.LastIndexByte(mat[:j], '\n') + 1
		if !strings.HasPrefix(mat[lineStart:], "//line ") {
			if n == 0 {
				return j
			}
			n--
		}
		off = j + 1
	}
	return -1
}

// goneCodeLastIndex is the offset of the last occurrence of s in the code
// of mat, outside its //line directives.
func goneCodeLastIndex(mat, s string) int {
	last := -1
	for n := 0; ; n++ {
		off := goneCodeIndex(mat, s, n)
		if off < 0 {
			return last
		}
		last = off
	}
}

// rangeOf returns the range OffsetRange gives for the n-th (0-based)
// occurrence of s in the code of mat.
func rangeOf(t *testing.T, m *protocol.Mapper, mat, s string, n int) protocol.Range {
	t.Helper()
	off := goneCodeIndex(mat, s, n)
	if off < 0 {
		t.Fatalf("occurrence %d of %q not found", n, s)
	}
	rng, err := m.OffsetRange(off, off+len(s))
	if err != nil {
		t.Fatal(err)
	}
	return rng
}

func rng(l1, c1, l2, c2 uint32) protocol.Range {
	return protocol.Range{Start: protocol.Position{Line: l1, Character: c1}, End: protocol.Position{Line: l2, Character: c2}}
}

// An identifier the printer moved onto a joined line must keep its own
// width: the end of its range is the end of the identifier in the source,
// not the start of the next printed token, which in the source may be on a
// later line (a trailing comma and a closing parenthesis).
func TestGoneRangeEndBeforeJoinedToken(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"func f(a, b int) int {\n" +
		"\treturn g(\n" +
		"\t\ta,\n" +
		"\t\tb,\n" +
		"\t)\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
func f(a, b int) int {
	return g(a, b)
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	if got, want := rangeOf(t, m, mat, "b", 1), rng(5, 2, 5, 3); got != want {
		t.Errorf("range of b in g(a, b) = %v, want %v", got, want)
	}
	if got, want := rangeOf(t, m, mat, "a, b", 1), rng(4, 2, 5, 3); got != want {
		t.Errorf("range of a, b in g(a, b) = %v, want %v", got, want)
	}
	off := goneCodeIndex(mat, "g(a", 0) + len("g(")
	got, err := m.OffsetRange(off, off+1)
	if err != nil {
		t.Fatal(err)
	}
	if want := rng(4, 2, 4, 3); got != want {
		t.Errorf("range of a in g(a, b) = %v, want %v", got, want)
	}
}

// A user identifier directly followed by a token the lowering inserted must
// keep its range: the end offset is the start of the generated token, but it
// still ends the user's identifier.
func TestGoneRangeEndAtGeneratedToken(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"type T entity {\n" +
		"\tPos\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
type T struct {
	Pos *ecs.Storage[Pos]
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	// Whichever printed Pos the alignment chose, the one it chose must map
	// to the whole source identifier, and the other one must not produce a
	// range outside the field line.
	for n := range 2 {
		got := rangeOf(t, m, mat, "Pos", n)
		if got.Start.Line != 3 || got.End.Line != 3 {
			t.Errorf("range of Pos #%d = %v, want on .gone line 4", n, got)
		}
	}
	full := rng(3, 1, 3, 4)
	if a, b := rangeOf(t, m, mat, "Pos", 0), rangeOf(t, m, mat, "Pos", 1); a != full && b != full {
		t.Errorf("ranges of Pos = %v, %v; want one of them %v", a, b, full)
	}
}

// The same, in a file without generated declarations: the lowering inserted
// tokens right after a user identifier (a call it wrapped around a value).
func TestGoneRangeEndAtInsertedToken(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"func f(v int) int {\n" +
		"\treturn v\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
func f(v int) int {
	return v.get()
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	if got, want := rangeOf(t, m, mat, "v.", 0), rng(3, 8, 3, 9); got.Start != want.Start {
		t.Errorf("range of v = %v, want start %v", got, want.Start)
	}
	off := goneCodeIndex(mat, "v.get", 0)
	got, err := m.OffsetRange(off, off+1)
	if err != nil {
		t.Fatal(err)
	}
	if want := rng(3, 8, 3, 9); got != want {
		t.Errorf("range of v in v.get() = %v, want %v", got, want)
	}
}

// The client edits the .gone source ahead of the last materialization: lines
// inserted above a declaration must not send its fields to their old lines.
func TestGoneStaleMaterialization(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"// added\n// by\n// the user\n\n" +
		"type S struct {\n" +
		"\tA int\n" +
		"\tB int\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
type S struct {
	A int
	B int
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	if got, want := rangeOf(t, m, mat, "B", 0), rng(8, 1, 8, 2); got != want {
		t.Errorf("range of B = %v, want %v", got, want)
	}
	off, err := m.PositionOffset(protocol.Position{Line: 8, Character: 1})
	if err != nil {
		t.Fatal(err)
	}
	if want := goneCodeIndex(mat, "B int", 0); off != want {
		t.Errorf("PositionOffset(B) = %d, want %d", off, want)
	}
}

// Columns are UTF-16, including after non-ASCII text on the same line.
func TestGoneUTF16Columns(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"func f() {\n" +
		"\ts := \"привет 😀\";   x := s\n" +
		"\t_ = x\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:3
func f() {
	s := "привет 😀"
	x := s
	_ = x
}
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	// "\ts := \"привет 😀\";   " is 1+5+1+6+1+2+1+1+3 = 21 UTF-16 units.
	if got, want := rangeOf(t, m, mat, "x", 0), rng(3, 21, 3, 22); got != want {
		t.Errorf("range of x = %v, want %v", got, want)
	}
	off, err := m.PositionOffset(protocol.Position{Line: 3, Character: 21})
	if err != nil {
		t.Fatal(err)
	}
	if want := goneCodeIndex(mat, "x := s", 0); off != want {
		t.Errorf("PositionOffset(x) = %d, want %d", off, want)
	}
}

// Every position inside a .gone file must map back to itself through the
// materialized text: the incoming then the outgoing mapping of a user
// identifier is the identity. This is what definition-then-hover relies on.
func TestGoneRoundTrip(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"// T is an entity.\n" +
		"type T entity {\n" +
		"\n" +
		"\tA int // first\n" +
		"\n" +
		"\tB, C float32\n" +
		"}\n\n" +
		"func (t T) Sum() float32 {\n" +
		"\treturn float32(t.A) +\n" +
		"\t\tt.B +\n" +
		"\t\tt.C\n" +
		"}\n"
	mat := fmt.Sprintf(`package p

//line %[1]s:4
type T struct {
	ecs.MetaTag `+"`ecs:\"archetype\"`"+`
	ecs.Archetype
	A int
	B, C float32
}
//line %[1]s:11
func (t T) Sum() float32 {
	return float32(t.A) + t.B + t.C
}
//line %[1]s.gen.go:4:6
func (t T) GetA() int { return t.A }
`, gonePath)
	m, _ := goneMaterialized(t, gonePath, mat)
	m.SetGoneSource([]byte(gone))

	lines := strings.Split(gone, "\n")
	for li, line := range lines {
		for ci := 0; ci < len(line); ci++ {
			if !isIdentStart(line[ci]) || ci > 0 && isIdentPart(line[ci-1]) {
				continue
			}
			if strings.Contains(line[:ci], "//") {
				break // a comment: not in the materialized text
			}
			word := line[ci:]
			for k := 0; k < len(word); k++ {
				if !isIdentPart(word[k]) {
					word = word[:k]
					break
				}
			}
			if word == "entity" {
				continue // lowered to struct
			}
			p := protocol.Position{Line: uint32(li), Character: uint32(ci)}
			off, err := m.PositionOffset(p)
			if err != nil {
				t.Errorf("PositionOffset(%q at %v): %v", word, p, err)
				continue
			}
			if !strings.HasPrefix(mat[off:], word) {
				t.Errorf("PositionOffset(%q at %v) = %d, at %q", word, p, off, mat[off:min(off+10, len(mat))])
				continue
			}
			back, err := m.OffsetPosition(off)
			if err != nil {
				t.Fatal(err)
			}
			if back != p {
				t.Errorf("round trip of %q: %v -> %d -> %v", word, p, off, back)
			}
		}
	}
}

func isIdentStart(b byte) bool { return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }
func isIdentPart(b byte) bool  { return isIdentStart(b) || b >= '0' && b <= '9' }

// The alignment of a big file whose every declaration the lowering changed
// must stay fast: it runs on the first position request of the file.
func TestGoneAlignmentLargeFile(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	var gone, mat strings.Builder
	gone.WriteString("package p\n\n")
	mat.WriteString("package p\n\n")
	line := 3
	for i := range 2000 {
		fmt.Fprintf(&gone, "type E%d entity {\n\tX%d int\n}\n\n", i, i)
		fmt.Fprintf(&mat, "//line %s:%d\ntype E%d struct {\n\tecs.MetaTag\n\tecs.Archetype\n\tX%d int\n}\n", gonePath, line, i, i)
		line += 4
	}
	matS := mat.String()
	m, _ := goneMaterialized(t, gonePath, matS)
	m.SetGoneSource([]byte(gone.String()))

	start := time.Now()
	off := goneCodeIndex(matS, "X1999 int", 0)
	pos, err := m.OffsetPosition(off)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second && !goneRaceEnabled {
		t.Errorf("first OffsetPosition took %v", d)
	}
	if want := (protocol.Position{Line: 2 + 1999*4 + 1, Character: 1}); pos != want {
		t.Errorf("OffsetPosition(X1999) = %v, want %v", pos, want)
	}
}

// A header-only parse of a .gone file (code actions and inlay hints parse
// only the imports) must not replace the line maps of the full parse: the
// next mapper made for the file (a definition target) took its token.File,
// whose line table ends after the imports, and reported every position past
// them at its materialized line (WorldMapViewEntity, .gone line 51, went to
// line 55).
func TestGoneHeaderParseKeepsLineMaps(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := "package p\n\n" +
		"import (\n\t\"fmt\"\n)\n\n" +
		"var _ = fmt.Sprint\n\n" +
		"func f() {\n\tfmt.Println(1)\n\tfmt.Println(2)\n\tfmt.Println(3)\n}\n\n\n\n\n\n" +
		"type E entity {\n" +
		"\tA int\n" +
		"}\n"
	// As the materializer prints it: one import per declaration, each
	// under its own directive.
	mat := fmt.Sprintf(`package p

//line %[1]s:4
import "fmt"
//line %[1]s:7
var _ = fmt.Sprint
//line %[1]s:9
func f() {
	fmt.Println(1)
	fmt.Println(2)
	fmt.Println(3)
}
//line %[1]s:19
type E struct {
	ecs.MetaTag `+"`ecs:\"archetype\"`"+`
	A int
}
`, gonePath)
	uri := protocol.URIFromPath(gonePath)
	protocol.SetGoneSource(uri, []byte(gone))
	defer protocol.SetGoneSource(uri, nil)

	parse := func(mode parser.Mode) {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, gonePath, mat, mode)
		if err != nil {
			t.Fatal(err)
		}
		protocol.SetGoneMapper(protocol.NewMapper(uri, []byte(mat)), fset.File(f.Pos()))
	}
	parse(parser.ParseComments)
	parse(parser.ImportsOnly | parser.ParseComments)

	m := protocol.NewMapper(uri, []byte(mat))
	off := goneCodeIndex(mat, "E struct", 0)
	got, err := m.OffsetRange(off, off+1)
	if err != nil {
		t.Fatal(err)
	}
	if want := rng(18, 5, 18, 6); got != want {
		t.Errorf("range of E after a header-only parse = %v, want %v", got, want)
	}

	// A mapper of another text (an older materialization) does not take the
	// registered maps either: it builds its own from its //line directives.
	older := strings.Replace(mat, ":19\n", ":20\n", 1)
	m = protocol.NewMapper(uri, []byte(older))
	off = goneCodeIndex(older, "E struct", 0)
	pos, err := m.OffsetPosition(off)
	if err != nil {
		t.Fatal(err)
	}
	if pos.Line != 18 && pos.Line != 19 {
		t.Errorf("OffsetPosition(E) in an older text = %v, want line 18 or 19", pos)
	}
}
