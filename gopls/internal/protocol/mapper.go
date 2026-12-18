// Copyright 2023 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package protocol

// This file defines Mapper, which wraps a file content buffer
// ([]byte) and provides efficient conversion between every kind of
// position representation.
//
// gopls uses four main representations of position:
//
// 1. byte offsets, e.g. (start, end int), starting from zero.
//
// 2. go/token notation. Use these types when interacting directly
//    with the go/* syntax packages:
//
// 	token.Pos
// 	token.FileSet
// 	token.File
//
//    Because File.Offset and File.Pos panic on invalid inputs,
//    we do not call them directly and instead use the safetoken package
//    for these conversions. This is enforced by a static check.
//
//    Beware also that the methods of token.File have two bugs for which
//    safetoken contains workarounds:
//    - #57490, whereby the parser may create ast.Nodes during error
//      recovery whose computed positions are out of bounds (EOF+1).
//    - #41029, whereby the wrong line number is returned for the EOF position.
//
// 3. the cmd package.
//
//    cmd.point = (line, col8, offset).
//    cmd.Span = (uri URI, start, end cmd.point)
//
//          Line and column are 1-based.
//          Columns are measured in bytes (UTF-8 codes).
//          All fields are optional.
//
//    These types are useful as intermediate conversions of validated
//    ranges. Since their fields are optional they are also useful for
//    parsing user-provided positions (e.g. in the CLI) before we have
//    access to file contents.
//
// 4. protocol, the LSP RPC message format.
//
//    protocol.Position = (Line, Character uint32)
//    protocol.Range = (start, end Position)
//    protocol.Location = (URI, protocol.Range)
//
//          Line and Character are 0-based.
//          Characters (columns) are measured in UTF-16 codes.
//
//    protocol.Mapper holds the (URI, Content) of a file, enabling
//    efficient mapping between byte offsets, cmd ranges, and
//    protocol ranges.

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/tools/gopls/internal/util/bug"
	"golang.org/x/tools/gopls/internal/util/safetoken"
)

// A Mapper wraps the content of a file and provides mapping
// between byte offsets and notations of position such as:
//
//   - (line, col8) pairs, where col8 is a 1-based UTF-8 column number
//     (bytes), as used by the go/token and cmd packages.
//
//   - (line, col16) pairs, where col16 is a 1-based UTF-16 column
//     number, as used by the LSP protocol.
//
// All conversion methods are named "FromTo", where From and To are the two types.
// For example, the PointPosition method converts from a Point to a Position.
//
// Mapper does not intrinsically depend on go/token-based
// representations.  Use safetoken to map between token.Pos <=> byte
// offsets, or the convenience methods such as PosPosition,
// NodePosition, or NodeRange.
//
// See overview comments at top of this file.
type Mapper struct {
	URI     DocumentURI
	Content []byte

	// Line-number information is requested only for a tiny
	// fraction of Mappers, so we compute it lazily.
	// Call initLines() before accessing fields below.
	linesOnce sync.Once
	lineStart []int // byte offset of start of ith line (0-based); last=EOF iff \n-terminated
	nonASCII  bool

	// GONE: the content is materialized Go, while the client's positions are
	// in the .gone source. These maps translate lines between the two.
	goneToMat    map[uint32]uint32 // .gone line -> materialized line, 0-based
	matToGone    map[uint32]uint32 // materialized line -> .gone line, 0-based
	goneFile     *token.File       // parsed materialized file with //line directives
	goneSource   []byte            // the .gone text the client edits
	goneGen      []bool            // per materialized line (0-based): generated code, see SetGoneFile
	goneOrigin   []Position        // per generated line: the .gone entity it was generated for
	goneIndexMu  sync.Mutex
	goneIndex    *goneSourceIndex // identifier index of goneSource, for outgoing positions
	goneIndexSrc []byte           // the source goneIndex was built from
	goneInitOnce sync.Once        // initializes the mapping from //line directives
	goneAlignMu  sync.Mutex
	goneAlign    *goneAlignment // token alignment of the materialized and .gone text
	goneAlignSrc []byte         // the source goneAlign was built from

	// TODO(adonovan): adding an extra lineStart entry for EOF
	// might simplify every method that accesses it. Try it out.
}

// Gone line maps registered by the parser, so that every mapper created for a
// .gone source (not only the package's parse mapper) translates positions.
var (
	goneMapsMu  sync.Mutex
	goneMaps    = make(map[DocumentURI]*goneInfo)
	goneSources = make(map[DocumentURI][]byte)
)

// SetGoneLines records the .gone <-> materialized line maps for a file.
func SetGoneLines(uri DocumentURI, tf *token.File, goneToMat, matToGone map[uint32]uint32) {
	goneMapsMu.Lock()
	defer goneMapsMu.Unlock()
	goneMaps[uri] = &goneInfo{tf: tf, toMat: goneToMat, toGone: matToGone, source: goneSources[uri]}
}

type goneInfo struct {
	tf     *token.File
	toMat  map[uint32]uint32
	toGone map[uint32]uint32
	source []byte
}

// SetGoneSource records the client's .gone text for a file, so requests can
// be resolved by the identifier under the cursor instead of a line guess.
func SetGoneSource(uri DocumentURI, content []byte) {
	goneMapsMu.Lock()
	defer goneMapsMu.Unlock()
	goneSources[uri] = content
	if info, ok := goneMaps[uri]; ok {
		info.source = content
	}
}

func (m *Mapper) SetGoneSource(content []byte) {
	m.goneSource = content
	m.goneIndexMu.Lock()
	m.goneIndex, m.goneIndexSrc = nil, nil
	m.goneIndexMu.Unlock()
	m.goneAlignMu.Lock()
	m.goneAlign, m.goneAlignSrc = nil, nil
	m.goneAlignMu.Unlock()
}

// NewMapper creates a new mapper for the given URI and content.
func NewMapper(uri DocumentURI, content []byte) *Mapper {
	m := &Mapper{URI: uri, Content: content}
	// Copy everything the mapper needs while holding the lock: files are
	// parsed and edited concurrently, and SetGoneSource rewrites both the
	// source registry and info.source.
	goneMapsMu.Lock()
	info, ok := goneMaps[uri]
	var gi goneInfo
	if ok {
		gi = *info
		if gi.source == nil {
			gi.source = goneSources[uri]
		}
	}
	goneMapsMu.Unlock()
	if ok {
		// The registered maps come from the last parse of the URI, which may
		// be of another text: an older materialization, or a header-only
		// parse whose token.File stops after the imports. Line maps of
		// another text send positions to wrong lines (past the header, to
		// the materialized line itself); the client text is the same for
		// any of them. initGoneFromContent builds the maps of this text.
		if goneTokCovers(gi.tf, content) {
			m.SetGoneLines(gi.toMat, gi.toGone)
			m.SetGoneFile(gi.tf)
		}
		m.SetGoneSource(gi.source)
	}
	return m
}

// goneTokCovers reports whether tf is the token.File of a complete parse of
// content: same size and a line table up to its last line. A header-only
// parse (parser.ImportsOnly) has the size, but its line table ends where the
// parser stopped.
func goneTokCovers(tf *token.File, content []byte) bool {
	if tf == nil || tf.Size() != len(content) {
		return false
	}
	lines := 1
	for i, b := range content {
		if b == '\n' && i+1 < len(content) {
			lines++
		}
	}
	return tf.LineCount() == lines
}

// IsGone reports whether the mapper presents a .gone source through the
// materialized Go text the GONE toolchain produced. Positions the server
// returns for such a file are already in the client's coordinates.
func (m *Mapper) IsGone() bool {
	if m.goneToMat != nil {
		return true
	}
	// The line maps may have been registered after the mapper was created: a
	// client builds its mapper before it opens the file.
	goneMapsMu.Lock()
	defer goneMapsMu.Unlock()
	_, ok := goneMaps[m.URI]
	return ok
}

// SetGoneLines makes the mapper translate between the .gone source the client
// sees and the materialized Go text gopls parses.
func (m *Mapper) SetGoneLines(goneToMat, matToGone map[uint32]uint32) {
	m.goneToMat = goneToMat
	m.matToGone = matToGone
}

// SetGoneFile attaches the parsed file so outgoing positions can ask the
// //line directives directly.
func (m *Mapper) SetGoneFile(tf *token.File) {
	m.goneFile = tf
	m.goneGen, m.goneOrigin = nil, nil
	if tf == nil {
		return
	}
	// A materialized line whose //line directive names another file (the
	// <file>.gone.gen.go of generated declarations) has no counterpart in
	// the .gone source. Decide it once per line, not once per position.
	//
	// The directive of a generated declaration carries the line and column
	// of the entity it was generated for (//line x.gone.gen.go:L:C; older
	// toolchains wrote :1). Every line of the declaration takes that origin,
	// so its positions lead to the entity, not to lines below it.
	m.initLines()
	same := NewGoneFileMatcher(m.URI)
	var origin Position
	for line := 1; line <= tf.LineCount(); line++ {
		start := tf.PositionFor(tf.LineStart(line), true)
		if start.Filename == "" || same.Match(start.Filename) {
			continue
		}
		if m.goneGen == nil {
			m.goneGen = make([]bool, tf.LineCount())
			m.goneOrigin = make([]Position, tf.LineCount())
		}
		m.goneGen[line-1] = true
		if m.afterLineDirective(line - 1) {
			origin = Position{}
			if start.Line > 0 {
				origin.Line = uint32(start.Line - 1)
			}
			if start.Column > 0 {
				origin.Character = uint32(start.Column - 1)
			}
		}
		m.goneOrigin[line-1] = origin
	}
}

// afterLineDirective reports whether the 0-based line of the content
// follows a //line directive.
func (m *Mapper) afterLineDirective(line int) bool {
	if line < 1 || line >= len(m.lineStart) {
		return false
	}
	return bytes.HasPrefix(m.Content[m.lineStart[line-1]:m.lineStart[line]], []byte("//line "))
}

// goneGeneratedOrigin returns the .gone position of the entity the
// generated code on the 0-based materialized line was generated for.
func (m *Mapper) goneGeneratedOrigin(line uint32) (Position, bool) {
	if int(line) < len(m.goneGen) && m.goneGen[line] {
		return m.goneOrigin[line], true
	}
	return Position{}, false
}

// GoneGenerated reports whether the byte offset of the materialized content
// lies in code the GONE toolchain generated. Such code has no position in
// the .gone source the client sees: OffsetPosition reports all of it at the
// entity it was generated for, so callers that enumerate positions
// (semantic tokens, inlay hints, references) should skip it rather than
// pile it up there. Callers after one place (definition) may keep it.
func (m *Mapper) GoneGenerated(offset int) bool {
	if offset < 0 || offset > len(m.Content) || !strings.HasSuffix(m.URI.Path(), ".gone") {
		return false
	}
	if m.goneDirectiveGenerated(offset) {
		return true
	}
	// A token the alignment left unmatched was inserted by the lowering:
	// it has no counterpart in the .gone source either. Do not map it onto
	// an unrelated source line (and do not count it as a user reference).
	if src, _ := m.goneSourceData(); src != nil {
		if al := m.goneAlignmentFor(src); al != nil {
			if i := al.matTokenAt(offset); i >= 0 {
				return al.mat[i].srcOff < 0
			}
		}
	}
	return false
}

// goneDirectiveGenerated reports whether the materialized line of offset
// carries a //line directive naming a generated .gone.gen.go file.
func (m *Mapper) goneDirectiveGenerated(offset int) bool {
	if m.goneGen == nil || offset < 0 || offset > len(m.Content) {
		return false
	}
	line, _, _ := m.line(offset)
	return line < len(m.goneGen) && m.goneGen[line]
}

// GoneGeneratedPos is GoneGenerated for a token.Pos of tf.
func (m *Mapper) GoneGeneratedPos(tf *token.File, pos token.Pos) bool {
	if tf == nil || !pos.IsValid() {
		return false
	}
	off, err := safetoken.Offset(tf, pos)
	return err == nil && m.GoneGenerated(off)
}

// goneLine returns the materialized line of a .gone line, extrapolating past
// the last mapped line.
func (m *Mapper) goneLine(line uint32) uint32 {
	if m.goneToMat == nil {
		return line
	}
	if mat, ok := m.goneToMat[line]; ok {
		return mat
	}
	for l := int(line) - 1; l >= 0; l-- {
		if mat, ok := m.goneToMat[uint32(l)]; ok {
			return mat + (line - uint32(l))
		}
	}
	return line
}

// initLines populates the lineStart table.
func (m *Mapper) initLines() {
	m.linesOnce.Do(func() {
		nlines := bytes.Count(m.Content, []byte("\n"))
		m.lineStart = make([]int, 1, nlines+1) // initially []int{0}
		for offset, b := range m.Content {
			if b == '\n' {
				m.lineStart = append(m.lineStart, offset+1)
			}
			if b >= utf8.RuneSelf {
				m.nonASCII = true
			}
		}
	})
}

// LineCol8Position converts a valid line and UTF-8 column number,
// both 1-based, to a protocol (UTF-16) position.
func (m *Mapper) LineCol8Position(line, col8 int) (Position, error) {
	// Report a bug for inputs that are invalid for any file content.
	if line < 1 {
		return Position{}, bug.Errorf("invalid 1-based line number: %d", line)
	}
	if col8 < 1 {
		return Position{}, bug.Errorf("invalid 1-based column number: %d", col8)
	}

	m.initLines()
	line0 := line - 1 // 0-based
	if !(0 <= line0 && line0 < len(m.lineStart)) {
		return Position{}, fmt.Errorf("line number %d out of range (max %d)", line, len(m.lineStart))
	}

	// content[start:end] is the preceding partial line.
	start := m.lineStart[line0]
	end := start + col8 - 1

	// Validate column.
	if end > len(m.Content) {
		return Position{}, fmt.Errorf("column is beyond end of file")
	} else if line0+1 < len(m.lineStart) && end >= m.lineStart[line0+1] {
		return Position{}, fmt.Errorf("column is beyond end of line")
	}

	char := UTF16Len(m.Content[start:end])
	return Position{Line: uint32(line0), Character: uint32(char)}, nil
}

// -- conversions from byte offsets --

// OffsetLocation converts a byte-offset interval to a protocol (UTF-16) location.
func (m *Mapper) OffsetLocation(start, end int) (Location, error) {
	rng, err := m.OffsetRange(start, end)
	if err != nil {
		return Location{}, err
	}
	return m.URI.Location(rng), nil
}

// OffsetRange converts a byte-offset interval to a protocol (UTF-16) range.
func (m *Mapper) OffsetRange(start, end int) (Range, error) {
	if start > end {
		return Range{}, fmt.Errorf("start offset (%d) > end (%d)", start, end)
	}
	startPosition, err := m.OffsetPosition(start)
	if err != nil {
		return Range{}, fmt.Errorf("start: %v", err)
	}
	// GONE: the end of a non-empty range closes the token before it. In the
	// .gone source the next printed token may be lines away (a trailing
	// comma, a closing parenthesis the printer joined onto the line), or
	// have no counterpart at all.
	endPosition, err := m.offsetPositionSide(end, end > start)
	if err != nil {
		return Range{}, fmt.Errorf("end: %v", err)
	}
	// GONE: an end in generated code is anchored at its entity, elsewhere
	// in the .gone source. A range with one end there collapses onto its
	// other end, in user code, rather than end before it starts or span
	// unrelated lines.
	if m.goneGen != nil {
		endGenOff := end
		if end > start {
			endGenOff = end - 1
		}
		switch startGen, endGen := m.GoneGenerated(start), m.GoneGenerated(endGenOff); {
		case startGen && !endGen:
			startPosition = endPosition
		case endGen && !startGen:
			endPosition = startPosition
		case startGen && endGen && end > start && startPosition == endPosition:
			// A whole range in generated code (the name of a generated
			// declaration, a definition target) is at its entity: give it
			// the extent of the name there, a field or a type, rather than
			// an empty range the client cannot show.
			endPosition = m.goneIdentEnd(startPosition)
		}
	}
	if m.goneFile != nil && ComparePosition(endPosition, startPosition) < 0 {
		// User code is materialized in source order, so this is a mapping
		// error: record it, but give the client a range it accepts.
		bug.Reportf("gone: offsets %d-%d of %s map to inverted range %v-%v", start, end, m.URI, startPosition, endPosition)
		endPosition = startPosition
	}
	return Range{Start: startPosition, End: endPosition}, nil
}

// goneIdentEnd returns the end of the identifier that starts at p in the
// .gone source, or p if none starts there.
func (m *Mapper) goneIdentEnd(p Position) Position {
	src, _ := m.goneSourceData()
	if src == nil {
		return p
	}
	line := src
	for i := uint32(0); i < p.Line; i++ {
		nl := bytes.IndexByte(line, '\n')
		if nl < 0 {
			return p
		}
		line = line[nl+1:]
	}
	if nl := bytes.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	// UTF-16 column to byte offset in the line.
	col, off := uint32(0), 0
	for off < len(line) && col < p.Character {
		r, size := utf8.DecodeRune(line[off:])
		off += size
		col += uint32(utf16.RuneLen(r))
	}
	if col != p.Character {
		return p
	}
	end := p
	for off < len(line) {
		r, size := utf8.DecodeRune(line[off:])
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		off += size
		end.Character += uint32(utf16.RuneLen(r))
	}
	return end
}

// OffsetPosition converts a byte offset to a protocol (UTF-16) position.
func (m *Mapper) OffsetPosition(offset int) (Position, error) {
	return m.offsetPositionSide(offset, false)
}

// offsetPositionSide is OffsetPosition. For a .gone mapper, atEnd says that
// offset ends a range: at a token boundary it then belongs to the token
// ending there rather than to the one starting there.
func (m *Mapper) offsetPositionSide(offset int, atEnd bool) (Position, error) {
	pos, err := m.offsetPosition(offset)
	if err != nil {
		return pos, err
	}
	m.goneInitOnce.Do(m.initGoneFromContent)
	if m.goneFile != nil && int(pos.Line) < m.goneFile.LineCount() {
		start := m.goneFile.PositionFor(m.goneFile.LineStart(int(pos.Line)+1), true)
		if origin, ok := m.goneGeneratedOrigin(pos.Line); ok {
			// Generated code: the materializer names it <file>.gone.gen.go, a
			// file the client does not have. Its lines are not lines of the
			// .gone source, so every position in it is reported at the
			// entity it was generated for (the start of the source, for
			// toolchains that did not record it).
			return origin, nil
		}
		if start.Filename != "" && start.Line > 0 {
			want := Position{Line: uint32(start.Line - 1), Character: pos.Character}
			// A //line directive without a column reports Column 0; only a
			// directive with one shifts the position inside the line.
			if start.Column > 0 {
				want.Character += uint32(start.Column - 1)
			}
			// The directive only places the start of the declaration. Its
			// printed text drops blank lines and comments and may be laid out
			// differently, so the line arithmetic can land above a field or
			// a struct (by as many lines as the printer dropped). The
			// identifier around the offset is the same in both texts: look it
			// up in the .gone source, preferring the candidate in the
			// declaration and on the line it was printed from.
			if src, _ := m.goneSourceData(); src != nil {
				if got, ok := m.goneAlignedPosition(offset, atEnd, src, want); ok {
					return got, nil
				}
				if got, ok := m.goneSourcePosition(offset, int(pos.Line), want, src); ok {
					return got, nil
				}
			}
			pos = want
		}
	} else if m.matToGone != nil {
		if line, ok := m.matToGone[pos.Line]; ok {
			pos.Line = line
		}
	}
	return pos, nil
}

func (m *Mapper) offsetPosition(offset int) (Position, error) {
	if !(0 <= offset && offset <= len(m.Content)) {
		return Position{}, fmt.Errorf("invalid offset %d (want 0-%d)", offset, len(m.Content))
	}
	// No error may be returned after this point,
	// even if the offset does not fall at a rune boundary.

	line, col16 := m.lineCol16(offset)
	return Position{Line: uint32(line), Character: uint32(col16)}, nil
}

// lineCol16 converts a valid byte offset to line and UTF-16 column numbers, both 0-based.
func (m *Mapper) lineCol16(offset int) (int, int) {
	line, start, cr := m.line(offset)
	var col16 int
	if m.nonASCII {
		col16 = UTF16Len(m.Content[start:offset])
	} else {
		col16 = offset - start
	}
	if cr {
		col16-- // retreat from \r at line end
	}
	return line, col16
}

// OffsetLineCol8 converts a valid byte offset to line and UTF-8 column numbers, both 1-based.
func (m *Mapper) OffsetLineCol8(offset int) (int, int) {
	line, start, cr := m.line(offset)
	col8 := offset - start
	if cr {
		col8-- // retreat from \r at line end
	}
	return line + 1, col8 + 1
}

// line returns:
// - the 0-based index of the line that encloses the (valid) byte offset;
// - the start offset of that line; and
// - whether the offset denotes a carriage return (\r) at line end.
func (m *Mapper) line(offset int) (int, int, bool) {
	m.initLines()
	// In effect, binary search returns a 1-based result.
	line := sort.Search(len(m.lineStart), func(i int) bool {
		return offset < m.lineStart[i]
	})

	// Adjustment for line-endings: \r|\n is the same as |\r\n.
	var eol int
	if line == len(m.lineStart) {
		eol = len(m.Content) // EOF
	} else {
		eol = m.lineStart[line] - 1
	}
	cr := offset == eol && offset > 0 && m.Content[offset-1] == '\r'

	line-- // 0-based

	return line, m.lineStart[line], cr
}

// -- conversions from protocol (UTF-16) domain --

// RangeOffsets converts a protocol (UTF-16) range to start/end byte offsets.
func (m *Mapper) RangeOffsets(r Range) (int, int, error) {
	start, err := m.PositionOffset(r.Start)
	if err != nil {
		return 0, 0, err
	}
	end, err := m.PositionOffset(r.End)
	if err != nil {
		return 0, 0, err
	}
	if start > end {
		return 0, 0, fmt.Errorf("start (offset %d) > end (offset %d)", start, end)
	}
	return start, end, nil
}

// PositionOffset converts a protocol (UTF-16) position to a byte offset.
func (m *Mapper) PositionOffset(p Position) (int, error) {
	// A mapper is created when its file is parsed, which may happen before the
	// client opens the .gone source (the source and the parsed file are
	// registered later). Look them up on demand rather than trusting only what
	// existed at creation time.
	m.goneInitOnce.Do(m.initGoneFromContent)
	src, tf := m.goneSourceData()
	if src != nil {
		if off, ok := m.goneAlignedOffset(p, src); ok {
			return off, nil
		}
	}
	if src != nil && tf != nil {
		if off, ok := m.goneTokenOffset(p, src, tf); ok {
			return off, nil
		}
	}
	if m.goneToMat != nil {
		p.Line = m.goneLine(p.Line)
		off, err := m.positionOffset(p)
		if err == nil {
			return off, nil
		}
		// A .gone line may be shorter or absent in the materialized text;
		// clamp to the end of the mapped line instead of failing the request.
		m.initLines()
		if p.Line < uint32(len(m.lineStart)) {
			start := m.lineStart[p.Line]
			end := start
			for end < len(m.Content) && m.Content[end] != '\n' {
				end++
			}
			return end, nil
		}
		return off, err
	}
	return m.positionOffset(p)
}

func (m *Mapper) positionOffset(p Position) (int, error) {
	m.initLines()

	// Validate line number.
	if p.Line > uint32(len(m.lineStart)) {
		return 0, fmt.Errorf("line number %d out of range 0-%d", p.Line, len(m.lineStart))
	} else if p.Line == uint32(len(m.lineStart)) {
		if p.Character == 0 {
			return len(m.Content), nil // EOF
		}
		return 0, fmt.Errorf("column is beyond end of file")
	}

	offset := m.lineStart[p.Line]
	content := m.Content[offset:] // rest of file from start of enclosing line

	// Advance bytes up to the required number of UTF-16 codes.
	col8 := 0
	for col16 := 0; col16 < int(p.Character); col16++ {
		r, sz := utf8.DecodeRune(content)
		if sz == 0 {
			return 0, fmt.Errorf("column is beyond end of file")
		}
		if r == '\n' {
			return 0, fmt.Errorf("column is beyond end of line")
		}
		if sz == 1 && r == utf8.RuneError {
			return 0, fmt.Errorf("buffer contains invalid UTF-8 text")
		}
		content = content[sz:]

		if r >= 0x10000 {
			col16++ // rune was encoded by a pair of surrogate UTF-16 codes

			if col16 == int(p.Character) {
				break // requested position is in the middle of a rune
			}
		}
		col8 += sz
	}
	return offset + col8, nil
}

// -- go/token domain convenience methods --

// PosPosition converts a token pos to a protocol (UTF-16) position.
func (m *Mapper) PosPosition(tf *token.File, pos token.Pos) (Position, error) {
	offset, err := safetoken.Offset(tf, pos)
	if err != nil {
		return Position{}, err
	}
	return m.OffsetPosition(offset)
}

// PosLocation converts a token range to a protocol (UTF-16) location.
func (m *Mapper) PosLocation(tf *token.File, start, end token.Pos) (Location, error) {
	startOffset, endOffset, err := safetoken.Offsets(tf, start, end)
	if err != nil {
		return Location{}, err
	}
	rng, err := m.OffsetRange(startOffset, endOffset)
	if err != nil {
		return Location{}, err
	}
	return m.URI.Location(rng), nil
}

// PosRange converts a token range to a protocol (UTF-16) range.
func (m *Mapper) PosRange(tf *token.File, start, end token.Pos) (Range, error) {
	startOffset, endOffset, err := safetoken.Offsets(tf, start, end)
	if err != nil {
		return Range{}, err
	}
	return m.OffsetRange(startOffset, endOffset)
}

// PosText returns the source text for the token range.
func (m *Mapper) PosText(tf *token.File, start, end token.Pos) ([]byte, error) {
	startOffset, endOffset, err := safetoken.Offsets(tf, start, end)
	if err != nil {
		return nil, err
	}
	return m.Content[startOffset:endOffset], nil
}

// NodeRange converts a syntax node range to a protocol (UTF-16) range.
func (m *Mapper) NodeRange(tf *token.File, node ast.Node) (Range, error) {
	return m.PosRange(tf, node.Pos(), node.End())
}

// NodeText returns the source text for syntax node range.
func (m *Mapper) NodeText(tf *token.File, node ast.Node) ([]byte, error) {
	return m.PosText(tf, node.Pos(), node.End())
}

// LocationTextDocumentPositionParams converts its argument to its result.
func LocationTextDocumentPositionParams(loc Location) TextDocumentPositionParams {
	return TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: loc.URI},
		Range:        loc.Range,
		Position:     loc.Range.Start, // not used
	}
}

// SameGoneFile reports whether name, a file name from a //line directive of
// materialized text, is the .gone source uri. The toolchain writes the name
// as the compiler saw it, so separators and, on Windows, the case of the
// drive letter may differ from the client's URI.
func SameGoneFile(name string, uri DocumentURI) bool {
	return NewGoneFileMatcher(uri).Match(name)
}

// GoneFileMatcher is SameGoneFile for many names against one uri: the uri
// is normalized once, and the last answer is kept, since the names of one
// materialized file are only the source and its generated file.
type GoneFileMatcher struct {
	path, key        string
	lastName         string
	lastSame, cached bool
}

func NewGoneFileMatcher(uri DocumentURI) *GoneFileMatcher {
	path := uri.Path()
	return &GoneFileMatcher{path: path, key: goneFileKey(path)}
}

func (g *GoneFileMatcher) Match(name string) bool {
	if name == g.path {
		return true
	}
	if g.cached && name == g.lastName {
		return g.lastSame
	}
	g.lastName, g.lastSame, g.cached = name, goneFileKey(name) == g.key, true
	return g.lastSame
}

// goneFileKey normalizes a file name for comparison: separators, and on
// Windows the case.
func goneFileKey(name string) string {
	key := filepath.ToSlash(filepath.Clean(name))
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return key
}

// goneSourceData returns the client's .gone source and the parsed
// materialized file. A mapper is created when its file is parsed, which may
// happen before the client opens the source: look both up in the registry
// when the mapper does not have them yet.
func (m *Mapper) goneSourceData() ([]byte, *token.File) {
	src, tf := m.goneSource, m.goneFile
	if src == nil || tf == nil {
		goneMapsMu.Lock()
		if src == nil {
			src = goneSources[m.URI]
		}
		if tf == nil {
			if info, ok := goneMaps[m.URI]; ok && goneTokCovers(info.tf, m.Content) {
				tf = info.tf
			}
		}
		goneMapsMu.Unlock()
	}
	if src == nil && strings.HasSuffix(m.URI.Path(), ".gone") {
		// A .gone file that is not open in an editor has no client text in
		// the registry: the server only sees its materialized Go view. The
		// source is on disk. Record it when nobody registered one meanwhile
		// (an open buffer always wins over the file on disk).
		if data, err := os.ReadFile(m.URI.Path()); err == nil {
			goneMapsMu.Lock()
			if prev := goneSources[m.URI]; prev != nil {
				src = prev
			} else {
				goneSources[m.URI] = data
				if info, ok := goneMaps[m.URI]; ok && info.source == nil {
					info.source = data
				}
				src = data
			}
			goneMapsMu.Unlock()
		}
	}
	return src, tf
}

// goneSourceIndex is the identifier index of a .gone source: the start of
// every line and the byte offsets of its IDENT tokens. It lets an outgoing
// position find the .gone identifier the printed Go text came from. The
// //line directive only places the start of the declaration; the printer
// drops blank lines and comments inside it and may lay it out differently,
// so its line number can land on another field or statement.
type goneSourceIndex struct {
	lines  []int // byte offset of the start of each line, 0-based
	idents map[string][]int
}

func newGoneSourceIndex(src []byte) *goneSourceIndex {
	x := &goneSourceIndex{lines: []int{0}, idents: make(map[string][]int)}
	for i, b := range src {
		if b == '\n' {
			x.lines = append(x.lines, i+1)
		}
	}
	fset := token.NewFileSet()
	f := fset.AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(f, src, func(token.Position, string) {}, 0)
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.IDENT {
			x.idents[lit] = append(x.idents[lit], f.Offset(pos))
		}
	}
	return x
}

// lineAt returns the 0-based line of the source offset.
func (x *goneSourceIndex) lineAt(offset int) int {
	return sort.Search(len(x.lines), func(i int) bool { return offset < x.lines[i] }) - 1
}

func (x *goneSourceIndex) lineText(src []byte, line int) []byte {
	start := x.lines[line]
	end := len(src)
	if line+1 < len(x.lines) {
		end = x.lines[line+1]
	}
	return src[start:end]
}

// goneIndexFor returns the identifier index of src, building it once per
// source text.
func (m *Mapper) goneIndexFor(src []byte) *goneSourceIndex {
	m.goneIndexMu.Lock()
	defer m.goneIndexMu.Unlock()
	same := len(m.goneIndexSrc) == len(src) &&
		(len(src) == 0 || &m.goneIndexSrc[0] == &src[0])
	if m.goneIndex == nil || !same {
		m.goneIndex = newGoneSourceIndex(src)
		m.goneIndexSrc = src
	}
	return m.goneIndex
}

// normalizeGoneLine collapses runs of white space, so that the syntax
// printer's alignment of a field differs no more from the source.
func normalizeGoneLine(line []byte) string {
	return strings.Join(strings.Fields(string(line)), " ")
}

// goneLineMatches reports whether the printed line is the source line
// (possibly with a comment its printer dropped).
func goneLineMatches(srcLine, matLine string) bool {
	return srcLine == matLine || matLine != "" && strings.HasPrefix(srcLine, matLine+" ")
}

// goneSourcePosition maps the identifier at (or ending at) offset of the
// materialized text to the same identifier in the client's .gone source.
// want is the position line arithmetic guessed, used to choose between
// repeated names in the declaration. matLine is the 0-based line of offset
// in the materialized text.
func (m *Mapper) goneSourcePosition(offset, matLine int, want Position, src []byte) (Position, bool) {
	start := offset
	if start < len(m.Content) && isGoneIdent(m.Content[start]) {
		for start > 0 && isGoneIdent(m.Content[start-1]) {
			start--
		}
	} else {
		for start > 0 && isGoneIdent(m.Content[start-1]) {
			start--
		}
		if start == offset {
			return Position{}, false // not an identifier
		}
	}
	end := start
	for end < len(m.Content) && isGoneIdent(m.Content[end]) {
		end++
	}
	if end == start {
		return Position{}, false
	}
	delta := offset - start

	idx := m.goneIndexFor(src)
	cands := idx.idents[string(m.Content[start:end])]
	if len(cands) == 0 {
		return Position{}, false
	}

	// The identifier normally lies in the declaration the //line directive
	// above it names, not in another declaration that happens to use the
	// same name.
	lo, hi := m.goneDeclarationBounds(matLine)
	inWindow := func(line int) bool { // 1-based
		return lo == 0 || line >= lo && line < hi
	}
	anyInWindow := false
	for _, cand := range cands {
		if inWindow(idx.lineAt(cand) + 1) {
			anyInWindow = true
			break
		}
	}

	// Compare the surrounding line with the materialized one: for a field or
	// a struct it is the same text after white space is normalized.
	m.initLines()
	matStart := m.lineStart[matLine]
	matEnd := len(m.Content)
	if matLine+1 < len(m.lineStart) {
		matEnd = m.lineStart[matLine+1]
	}
	matNorm := normalizeGoneLine(m.Content[matStart:matEnd])

	best, bestMatch := -1, false
	bestDist, bestCol := 0, 0
	for _, cand := range cands {
		li := idx.lineAt(cand)
		if li < 0 || li >= len(idx.lines) || anyInWindow && !inWindow(li+1) {
			continue
		}
		match := goneLineMatches(normalizeGoneLine(idx.lineText(src, li)), matNorm)
		dist := li + 1 - (int(want.Line) + 1)
		if dist < 0 {
			dist = -dist
		}
		col := UTF16Len(src[idx.lines[li]:cand])
		colDist := col - int(want.Character)
		if colDist < 0 {
			colDist = -colDist
		}
		if best < 0 || match && !bestMatch ||
			match == bestMatch && (dist < bestDist || dist == bestDist && colDist < bestCol) {
			best, bestMatch, bestDist, bestCol = cand, match, dist, colDist
		}
	}
	if best < 0 {
		return Position{}, false
	}
	target := best + delta
	line := idx.lineAt(target)
	if line < 0 {
		return Position{}, false
	}
	return Position{
		Line:      uint32(line),
		Character: uint32(UTF16Len(src[idx.lines[line]:target])),
	}, true
}

// goneDeclarationBounds returns the .gone lines [lo, hi) (1-based) of the
// top-level declaration that contains the 0-based materialized line. A
// //line directive names the declaration's first line; the next directive
// that names the same .gone file starts the next declaration. It returns
// 0, 0 when no such bounds are found.
func (m *Mapper) goneDeclarationBounds(matLine int) (int, int) {
	if m.goneFile == nil {
		return 0, 0
	}
	m.initLines()
	same := NewGoneFileMatcher(m.URI)
	lineCount := m.goneFile.LineCount()
	directive := func(i int) (int, bool) {
		if i < 0 || i+1 >= len(m.lineStart) {
			return 0, false
		}
		if !bytes.HasPrefix(m.Content[m.lineStart[i]:m.lineStart[i+1]], []byte("//line ")) {
			return 0, false
		}
		// The directive positions the line after it, which is 1-based i+2.
		if i+2 > lineCount {
			return 0, false
		}
		p := m.goneFile.PositionFor(m.goneFile.LineStart(i+2), true)
		if p.Filename == "" || !same.Match(p.Filename) {
			return 0, false
		}
		return p.Line, true
	}
	lo := 0
	for i := matLine - 1; i >= 0; i-- {
		if line, ok := directive(i); ok {
			lo = line
			break
		}
	}
	if lo == 0 {
		return 0, 0
	}
	hi := math.MaxInt
	for i := matLine + 1; i < len(m.lineStart); i++ {
		if line, ok := directive(i); ok {
			hi = line
			break
		}
	}
	return lo, hi
}

func isGoneIdent(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// goneTokenOffset maps a client position in the .gone source to the offset of
// the same identifier in the materialized text. Line arithmetic is not enough
// once a declaration is expanded, but the identifier under the cursor is a
// reliable anchor.
func (m *Mapper) goneTokenOffset(p Position, src []byte, tf *token.File) (int, bool) {
	line := int(p.Line)
	start := 0
	for i := 0; i < line; i++ {
		j := bytes.IndexByte(src[start:], '\n')
		if j < 0 {
			return 0, false
		}
		start += j + 1
	}
	end := len(src)
	if j := bytes.IndexByte(src[start:], '\n'); j >= 0 {
		end = start + j
	}
	col := start + int(p.Character)
	if col > end {
		col = end
	}
	if col < start {
		col = start
	}
	identStart := col
	for identStart > start && isGoneIdent(src[identStart-1]) {
		identStart--
	}
	identEnd := identStart
	for identEnd < end && isGoneIdent(src[identEnd]) {
		identEnd++
	}
	if identStart == identEnd {
		return 0, false
	}
	token := string(src[identStart:identEnd])
	delta := col - identStart

	same := NewGoneFileMatcher(m.URI)
	best, bestDistance := -1, int(^uint(0)>>1)
	for off := 0; off+len(token) <= len(m.Content); {
		j := bytes.Index(m.Content[off:], []byte(token))
		if j < 0 {
			break
		}
		off += j
		before := off == 0 || !isGoneIdent(m.Content[off-1])
		after := off+len(token) == len(m.Content) || !isGoneIdent(m.Content[off+len(token)])
		if before && after {
			// Identifiers in comments are not objects; skip them.
			lineStart := off
			for lineStart > 0 && m.Content[lineStart-1] != '\n' {
				lineStart--
			}
			if bytes.Contains(m.Content[lineStart:off], []byte("//")) {
				off += len(token)
				continue
			}
			pos := tf.Pos(off)
			// Generated code (<file>.gen.go) numbers its own lines; a hit
			// there is never what the client points at.
			if srcPos := tf.PositionFor(pos, true); pos.IsValid() && same.Match(srcPos.Filename) {
				distance := srcPos.Line - (line + 1)
				if distance < 0 {
					distance = -distance
				}
				if distance < bestDistance {
					best, bestDistance = off, distance
				}
				if distance == 0 {
					break
				}
			}
		}
		off += len(token)
	}
	if best < 0 {
		return 0, false
	}
	if delta > len(token) {
		delta = len(token)
	}
	return best + delta, true
}
