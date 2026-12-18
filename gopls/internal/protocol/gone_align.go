// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package protocol

import (
	"go/scanner"
	"go/token"
	"sort"
	"unicode/utf8"

	"golang.org/x/tools/internal/diff/lcs"
)

// goneAlignToken is a token of the materialized Go text, together with the
// .gone token it was printed from. srcOff < 0 means the materialized token
// has no counterpart in the .gone source: the toolchain generated it
// (lowering entity/query/world/bits declarations, generated field lists,
// enum tables, ...).
type goneAlignToken struct {
	off, end       int
	srcOff, srcEnd int
}

// goneAlignment is the token correspondence between the materialized Go text
// gopls parses and the .gone source the client edits.
//
// The //line directives name only the line a top-level declaration starts
// on. The materializer prints the declaration's lowered AST: it drops blank
// lines, comments and source formatting, and inserts generated fields and
// bodies. Line arithmetic from the directive therefore lands a few, or
// dozens, of lines away from the source; it cannot even tell a generated
// field from a real one. Matching the token streams instead gives every
// materialized token its source token, and tells which ones have none.
type goneAlignment struct {
	mat      []goneAlignToken // user-code tokens of the materialized text
	src      []goneAlignToken // tokens of the .gone source
	srcMatch []int            // per src token: index into mat, or -1
}

// goneAlignmentFor returns the alignment of the materialized text with src,
// computing it once per source text.
func (m *Mapper) goneAlignmentFor(src []byte) *goneAlignment {
	m.goneInitOnce.Do(m.initGoneFromContent)

	m.goneAlignMu.Lock()
	defer m.goneAlignMu.Unlock()
	same := len(m.goneAlignSrc) == len(src) &&
		(len(src) == 0 || &m.goneAlignSrc[0] == &src[0])
	if m.goneAlign == nil || !same {
		m.goneAlign = buildGoneAlignment(m, src)
		m.goneAlignSrc = src
	}
	return m.goneAlign
}

// goneAlignWord is one Go token of a token stream used for alignment.
type goneAlignWord struct {
	off, end int
	key      string
}

// scanGoneAlignWords returns the tokens of data, skipping comments and the
// semicolons the scanner inserts at line ends (their positions follow the
// printed line breaks and would only add noise to the alignment).
func scanGoneAlignWords(data []byte) []goneAlignWord {
	fset := token.NewFileSet()
	f := fset.AddFile("", -1, len(data))
	var s scanner.Scanner
	s.Init(f, data, func(token.Position, string) {}, 0)
	var words []goneAlignWord
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.SEMICOLON {
			continue
		}
		text := lit
		if text == "" {
			text = tok.String()
		}
		off := f.Offset(pos)
		words = append(words, goneAlignWord{off: off, end: off + len(text), key: text})
	}
	return words
}

// buildGoneAlignment aligns the tokens of the printable Go text with the
// tokens of the .gone source. It excludes tokens that the //line directives
// mark as generated (.gone.gen.go lines); everything else is aligned, and a
// materialized token left unmatched is code the lowering generated.
func buildGoneAlignment(m *Mapper, src []byte) *goneAlignment {
	all := scanGoneAlignWords(m.Content)
	mat := make([]goneAlignWord, 0, len(all))
	for _, w := range all {
		if !m.goneDirectiveGenerated(w.off) {
			mat = append(mat, w)
		}
	}
	srcWords := scanGoneAlignWords(src)

	matKeys := make([]string, len(mat))
	for i, w := range mat {
		matKeys[i] = w.key
	}
	srcKeys := make([]string, len(srcWords))
	for i, w := range srcWords {
		srcKeys[i] = w.key
	}

	// The default limit of DiffLines is too small for files the lowering
	// changed a lot; without a full alignment the rest of such a file would
	// be reported as generated. Pass the largest possible bound (number of
	// tokens): the algorithm allocates only as much as the actual difference
	// needs.
	diffs := lcs.DiffLinesLimit(matKeys, srcKeys, len(mat)+len(srcWords)+1)

	matMatch := make([]int, len(mat))
	srcMatch := make([]int, len(srcWords))
	for i := range matMatch {
		matMatch[i] = -1
	}
	for i := range srcMatch {
		srcMatch[i] = -1
	}
	ai, bi := 0, 0
	for _, d := range diffs {
		for ai < d.Start && bi < d.ReplStart {
			matMatch[ai] = bi
			srcMatch[bi] = ai
			ai++
			bi++
		}
		if ai != d.Start || bi != d.ReplStart {
			return nil // malformed alignment; caller falls back to the line maps
		}
		ai, bi = d.End, d.ReplEnd
	}
	for ai < len(mat) && bi < len(srcWords) {
		matMatch[ai] = bi
		srcMatch[bi] = ai
		ai++
		bi++
	}

	al := &goneAlignment{
		mat:      make([]goneAlignToken, len(mat)),
		src:      make([]goneAlignToken, len(srcWords)),
		srcMatch: srcMatch,
	}
	for i, w := range mat {
		t := goneAlignToken{off: w.off, end: w.end, srcOff: -1, srcEnd: -1}
		if mi := matMatch[i]; mi >= 0 {
			t.srcOff, t.srcEnd = srcWords[mi].off, srcWords[mi].end
		}
		al.mat[i] = t
	}
	for i, w := range srcWords {
		al.src[i] = goneAlignToken{off: w.off, end: w.end}
	}
	return al
}

// matTokenAt returns the index of the materialized token at offset. A token
// starting at offset wins over the previous token ending there:
// GoneGenerated is asked at token starts (an identifier right after '.', '('
// or '{' is a different token from the punctuation before it).
func (a *goneAlignment) matTokenAt(offset int) int {
	return a.matTokenAtSide(offset, false)
}

// matTokenAtSide is matTokenAt; with atEnd, the token ending at offset wins
// over the next token starting there (offset is the end of a range).
func (a *goneAlignment) matTokenAtSide(offset int, atEnd bool) int {
	i := sort.Search(len(a.mat), func(i int) bool { return a.mat[i].off >= offset })
	if atEnd && i > 0 && a.mat[i-1].end == offset {
		return i - 1
	}
	if i < len(a.mat) && a.mat[i].off == offset {
		return i
	}
	if i > 0 && offset <= a.mat[i-1].end {
		return i - 1
	}
	return -1
}

// srcTokenAt returns the index of the source token at offset. A token
// starting at offset wins over the previous token ending there (a cursor
// position at an identifier start).
func (a *goneAlignment) srcTokenAt(offset int) int {
	i := sort.Search(len(a.src), func(i int) bool { return a.src[i].off >= offset })
	if i < len(a.src) && a.src[i].off == offset {
		return i
	}
	if i > 0 && offset <= a.src[i-1].end {
		return i - 1
	}
	return -1
}

// goneAlignedPosition maps a materialized offset to its .gone position using
// the token alignment. want is the line-arithmetic position, returned for a
// token the lowering generated (callers that enumerate positions should skip
// those via GoneGenerated; callers after one place may keep the anchor).
// atEnd: offset ends a range, see matTokenAtSide.
func (m *Mapper) goneAlignedPosition(offset int, atEnd bool, src []byte, want Position) (Position, bool) {
	al := m.goneAlignmentFor(src)
	if al == nil {
		return Position{}, false
	}
	i := al.matTokenAtSide(offset, atEnd)
	if i < 0 {
		return Position{}, false
	}
	t := al.mat[i]
	if t.srcOff < 0 {
		return want, true
	}
	so := t.srcOff + (offset - t.off)
	if so > t.srcEnd {
		so = t.srcEnd
	}
	return goneSourcePositionOf(src, m.goneIndexFor(src), so), true
}

// goneAlignedOffset maps a client position in the .gone source to the offset
// of the matching token in the materialized text.
func (m *Mapper) goneAlignedOffset(p Position, src []byte) (int, bool) {
	al := m.goneAlignmentFor(src)
	if al == nil {
		return 0, false
	}
	off, ok := goneSourceOffset(p, src, m.goneIndexFor(src))
	if !ok {
		return 0, false
	}
	i := al.srcTokenAt(off)
	if i < 0 {
		return 0, false
	}
	mi := al.srcMatch[i]
	if mi < 0 {
		return 0, false
	}
	s, t := al.src[i], al.mat[mi]
	d := off - s.off
	if d > t.end-t.off {
		d = t.end - t.off
	}
	return t.off + d, true
}

// goneSourceOffset converts a UTF-16 position in the .gone source to its
// byte offset.
func goneSourceOffset(p Position, src []byte, idx *goneSourceIndex) (int, bool) {
	if int(p.Line) >= len(idx.lines) {
		return 0, false
	}
	start := idx.lines[p.Line]
	end := len(src)
	if int(p.Line)+1 < len(idx.lines) {
		end = idx.lines[p.Line+1]
	}
	off, col := start, 0
	for col < int(p.Character) {
		if off >= end {
			return 0, false
		}
		r, size := utf8.DecodeRune(src[off:end])
		if r == '\n' {
			return 0, false
		}
		if r >= 0x10000 {
			if col+2 > int(p.Character) {
				return off, true // in the middle of a surrogate pair
			}
			col += 2
		} else {
			col++
		}
		off += size
	}
	return off, true
}

// goneSourcePositionOf converts a byte offset of the .gone source to a
// position using the source's line index.
func goneSourcePositionOf(src []byte, idx *goneSourceIndex, offset int) Position {
	line := idx.lineAt(offset)
	if line < 0 {
		line = 0
	}
	return Position{
		Line:      uint32(line),
		Character: uint32(UTF16Len(src[idx.lines[line]:offset])),
	}
}
