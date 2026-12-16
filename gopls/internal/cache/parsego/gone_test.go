// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package parsego_test

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/protocol"
)

// TestGoneLineStartsIncrease guards the line map of a .gone source whose
// one-line functions the materializer prints on three lines. Their closing
// lines number on into the source lines below (blank lines, the next
// function); they must not claim them, or a blank line maps into the next
// function's body and the start of a line falls after the start of the next
// one. Definition sliced the content between two such starts and crashed.
func TestGoneLineStartsIncrease(t *testing.T) {
	gonePath := filepath.Join(t.TempDir(), "x.gone")
	gone := `package p

type Id struct{ v int }

func (id Id) A() int { return id.v }

func (id Id) B() int { return id.A() }

func (id Id) C() int { return id.B() }
`
	mat := fmt.Sprintf(`package p

//line %[1]s:3
type Id struct {
	v int
}
//line %[1]s:5
func (id Id) A() int {
	return id.v
}
//line %[1]s:7
func (id Id) B() int {
	return id.A()
}
//line %[1]s:9
func (id Id) C() int {
	return id.B()
}
`, gonePath)

	uri := protocol.URIFromPath(gonePath)
	pgf, _ := parsego.Parse(context.Background(), token.NewFileSet(), uri, []byte(mat), parser.ParseComments, false)
	m := pgf.Mapper
	m.SetGoneSource([]byte(gone))

	prev := -1
	for line := range uint32(strings.Count(gone, "\n")) {
		off, err := m.PositionOffset(protocol.Position{Line: line})
		if err != nil {
			t.Fatalf("PositionOffset(%d:0): %v", line, err)
		}
		if off < prev {
			t.Errorf("line %d starts at offset %d, before line %d (%d)", line, off, line-1, prev)
		}
		prev = off
	}

	// Each function line still maps to its own declaration.
	for line, want := range map[uint32]string{4: "func (id Id) A()", 6: "func (id Id) B()", 8: "func (id Id) C()"} {
		off, err := m.PositionOffset(protocol.Position{Line: line})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(mat[off:], want) {
			t.Errorf("line %d maps to %q, want %q", line, mat[off:min(off+20, len(mat))], want)
		}
	}
}
