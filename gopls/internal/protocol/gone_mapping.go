// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package protocol

import (
	"bytes"
	"go/parser"
	"go/token"
	"math"
	"strings"
)

// SetGoneMapper teaches the mapper the line correspondence between the
// .gone source (what the client sees) and the materialized Go text (what
// gopls parsed). The materializer emits a //line directive before every
// top-level declaration, so tok already maps materialized lines to .gone
// lines; this inverts the mapping for client requests. The maps are also
// recorded in the registry for the other mappers of the same URI.
func SetGoneMapper(mapper *Mapper, tok *token.File) {
	if !strings.HasSuffix(mapper.URI.Path(), ".gone") {
		return
	}
	// A header-only parse (code actions, inlay hints and other requests that
	// need only the imports) stops after the import declarations: tok has no
	// lines past them. Its maps would cover only the header, and registered
	// for the URI they would replace those of the full parse for every
	// mapper made afterwards. The mapper builds complete maps from its
	// content on first use instead.
	if !goneTokCovers(tok, mapper.Content) {
		return
	}
	toMat := make(map[uint32]uint32)
	toGone := make(map[uint32]uint32)
	same := NewGoneFileMatcher(mapper.URI)

	// The .gone line of every materialized line, and whether a //line
	// directive of this file sits right above it (a declaration start).
	type matLine struct {
		gone      int // 1-based; 0 if the line is not of this file
		directive bool
	}
	n := tok.LineCount()
	lines := make([]matLine, n)
	content := mapper.Content
	prevStart := -1
	for line := 1; line <= n; line++ {
		start := tok.Offset(tok.LineStart(line))
		pos := tok.PositionFor(tok.LineStart(line), true)
		if same.Match(pos.Filename) {
			lines[line-1].gone = pos.Line
			lines[line-1].directive = prevStart >= 0 && start <= len(content) &&
				bytes.HasPrefix(content[prevStart:start], []byte("//line "))
		}
		prevStart = start
	}

	// A declaration printed on more lines than its source (a one-line .gone
	// function becomes three) numbers its last lines on into the source
	// lines of the declarations after it. Those lines must not claim them:
	// a blank .gone line then mapped into the next declaration's body, and
	// line starts stopped increasing. A line below a directive claims no
	// source line at or past the next declaration's, unless that one is
	// placed out of order, before its own.
	nextDecl := make([]int, n) // .gone line of the next declaration start below
	next := math.MaxInt
	for i := n - 1; i >= 0; i-- {
		nextDecl[i] = next
		if lines[i].directive {
			next = lines[i].gone
		}
	}
	declGone := 0 // .gone line of the declaration the line is in
	for i, l := range lines {
		if l.gone == 0 {
			continue
		}
		if l.directive {
			declGone = l.gone
		} else if l.gone >= nextDecl[i] && nextDecl[i] > declGone {
			toGone[uint32(i)] = uint32(l.gone - 1)
			continue
		}
		// The first materialized line with a source line is the user's own
		// declaration; later ones are generated code that inherited the
		// position and only skew the mapping.
		if _, ok := toMat[uint32(l.gone-1)]; !ok {
			toMat[uint32(l.gone-1)] = uint32(i)
		}
		if _, ok := toGone[uint32(i)]; !ok {
			toGone[uint32(i)] = uint32(l.gone - 1)
		}
	}
	if len(toMat) > 0 {
		mapper.SetGoneLines(toMat, toGone)
		mapper.SetGoneFile(tok)
		SetGoneLines(mapper.URI, tok, toMat, toGone)
	}
}

// initGoneFromContent builds the .gone line maps from a materialized Go
// text when no parse in this session has registered them. A definition that
// resolves to another package can find its target only through export data:
// no parsego.Parse ran for that file, so its Mapper came from the content
// (snapshot.ReadFile) and knows only the materialized line numbers. The
// //line directives in that content carry the .gone lines; parse them here.
func (m *Mapper) initGoneFromContent() {
	if m.goneFile != nil || !strings.HasSuffix(m.URI.Path(), ".gone") {
		return
	}
	if !bytes.Contains(m.Content, []byte("//line ")) {
		return // not materialized Go text
	}
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, m.URI.Path(), m.Content, parser.ParseComments|parser.SkipObjectResolution)
	if f == nil {
		return
	}
	tok := fset.File(f.Pos())
	if tok == nil {
		return
	}
	SetGoneMapper(m, tok)
}
