// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// GONE support: a .gone source is never parsed by gopls. The GONE toolchain
// lowers it to plain Go and the compiler writes a materialized copy plus an
// overlay manifest (see src/cmd/gone/materialize.go and
// src/cmd/compile/internal/gone/dump.go in the GONE repository):
//
//	{"Replace": {"<pkg>/zz_gone_materialized_0_x.go": "<cache>/x.go"},
//	 "Gone":    {"<pkg>/x.gone": "<pkg>/zz_gone_materialized_0_x.go"}}
//
// gopls reads that manifest from the path in $GONE_OVERLAY and treats the
// virtual generated files as if they were on disk:
//
//   - the go list overlay gets the materialized text, so the package loads;
//   - the metadata graph is asked for the .gone source when the virtual file
//     is the one go list reports;
//   - reads of both the .gone path and the virtual path answer with the
//     materialized Go text.
//
// The manifest is re-read when it changes, so a rebuild through `gone` is
// picked up by the next snapshot without restarting the server.

package cache

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/util/safetoken"
)

// goneOverlayFile is the driver's overlay manifest.
type goneOverlayFile struct {
	Replace map[string]string `json:"Replace"` // virtual .go path -> materialized file
	Gone    map[string]string `json:"Gone"`    // .gone path -> virtual .go path
}

// goneOverlay is the manifest indexed the way gopls asks questions.
type goneOverlay struct {
	gone    map[string]string // .gone path -> materialized file
	virtual map[string]string // .gone path -> virtual .go path
	source  map[string]string // virtual .go path -> .gone path
	replace map[string]string // virtual .go path -> materialized file

	// A virtual file that stands for no .gone source (generator output
	// kept in the cache, query files, the generated part of a .go source)
	// is a whole Go file of its own: gopls knows it by the file it names,
	// which the client can open, and go list by its virtual path.
	alias   map[string]string // virtual .go path -> its file
	aliasOf map[string]string // file -> virtual .go path
}

var (
	goneMu    sync.Mutex
	goneState *goneOverlay
	goneMod   time.Time
	goneSize  int64
)

// goneManifest returns the current manifest, reloading it when the file
// changes. It reports nil when GONE_OVERLAY is unset or unreadable.
func goneManifest() *goneOverlay {
	name := os.Getenv("GONE_OVERLAY")
	if name == "" {
		return nil
	}
	fi, err := os.Stat(name)
	if err != nil {
		return nil
	}

	goneMu.Lock()
	defer goneMu.Unlock()

	if goneState != nil && goneMod.Equal(fi.ModTime()) && goneSize == fi.Size() {
		return goneState
	}

	data, err := os.ReadFile(name)
	if err != nil {
		return nil
	}
	var ov goneOverlayFile
	if err := json.Unmarshal(data, &ov); err != nil {
		return nil
	}

	state := &goneOverlay{
		gone:    make(map[string]string, len(ov.Gone)),
		virtual: make(map[string]string, len(ov.Gone)),
		source:  make(map[string]string, len(ov.Gone)),
		replace: make(map[string]string, len(ov.Replace)),
		alias:   make(map[string]string),
		aliasOf: make(map[string]string),
	}
	for gone, virtual := range ov.Gone {
		state.virtual[gone] = virtual
		state.source[virtual] = gone
		if real, ok := ov.Replace[virtual]; ok {
			state.gone[gone] = real
		}
	}
	for virtual, real := range ov.Replace {
		state.replace[virtual] = real
		if _, ok := state.source[virtual]; !ok && real != "" {
			state.alias[virtual] = real
			state.aliasOf[real] = virtual
		}
	}
	goneState, goneMod, goneSize = state, fi.ModTime(), fi.Size()
	return state
}

// goneMaterializedPath reports the materialized Go file for a .gone path.
func goneMaterializedPath(path string) (string, bool) {
	if ov := goneManifest(); ov != nil {
		real, ok := ov.gone[path]
		return real, ok
	}
	return "", false
}

// goneVirtualPath reports the virtual generated .go path a .gone source is
// materialized to, the path go list reports in its file lists.
func goneVirtualPath(path string) (string, bool) {
	if ov := goneManifest(); ov != nil {
		virtual, ok := ov.virtual[path]
		return virtual, ok
	}
	return "", false
}

// goneQueryPath is the path a file= query of go list names for path: go list
// does not know a .gone source (its package lists the virtual file the
// source is materialized to), so a file load of the .gone path itself finds
// no package. gopls loads an open file that way whenever its package must be
// reloaded (MetadataForFile), and the .gone file would lose its package for
// good: every request on it then fails with "no package metadata".
//
// The file of an alias (goneAliasPath) is not in a package directory at
// all: go list knows it by its virtual path too.
func goneQueryPath(path string) string {
	if virtual, ok := goneVirtualPath(path); ok {
		return virtual
	}
	if ov := goneManifest(); ov != nil {
		if virtual, ok := ov.aliasOf[path]; ok {
			return virtual
		}
	}
	return path
}

// goneAliasPath reports the file a virtual file that stands for no .gone
// source names (goneOverlay.alias).
func goneAliasPath(path string) (string, bool) {
	if ov := goneManifest(); ov != nil {
		real, ok := ov.alias[path]
		return real, ok
	}
	return "", false
}

// goneSourceForVirtual reports the .gone source a virtual generated file
// stands for. The go list overlay compiles the virtual file; the client only
// knows the .gone path, so metadata and packages are rewritten to it.
func goneSourceForVirtual(path string) (string, bool) {
	if ov := goneManifest(); ov != nil {
		source, ok := ov.source[path]
		return source, ok
	}
	return "", false
}

// goneSourceURIs maps the virtual generated files of a package to their
// .gone sources, and the other virtual files to the files they name: a
// location in one (the definition of a generated function) must be a file
// the client can open, and the virtual path is in no directory (D98).
func goneSourceURIs(uris []protocol.DocumentURI) []protocol.DocumentURI {
	for i, uri := range uris {
		if source, ok := goneSourceForVirtual(uri.Path()); ok {
			uris[i] = protocol.URIFromPath(source)
		} else if real, ok := goneAliasPath(uri.Path()); ok {
			uris[i] = protocol.URIFromPath(real)
		}
	}
	return uris
}

// goneReplacementPath reports the materialized file behind a virtual path.
func goneReplacementPath(path string) (string, bool) {
	if ov := goneManifest(); ov != nil {
		real, ok := ov.replace[path]
		return real, ok
	}
	return "", false
}

// goneReplacementContents returns the materialized text of the virtual
// generated files for the go list overlay.
func goneReplacementContents() map[string][]byte {
	ov := goneManifest()
	if ov == nil {
		return nil
	}
	// A GOROOT .gone file is reported by go list as GoneFiles and compiled
	// directly; overlaying a second virtual copy would declare everything
	// twice.
	gorootSrc := filepath.Join(os.Getenv("GOROOT"), "src")

	out := make(map[string][]byte, len(ov.replace))
	for virtual, real := range ov.replace {
		if gorootSrc != "" && strings.HasPrefix(virtual, gorootSrc+string(filepath.Separator)) {
			continue
		}
		if data, err := os.ReadFile(real); err == nil {
			out[virtual] = data
		}
	}
	return out
}

// metadataForFile returns the packages containing uri. A .gone source is not
// in go list's file list (its materialized .go file is), so fall back to the
// virtual file.
func metadataForFile(g *metadata.Graph, uri protocol.DocumentURI) []*metadata.Package {
	if pkgs := g.ForFile[uri]; len(pkgs) > 0 {
		return pkgs
	}
	if virtual, ok := goneVirtualPath(uri.Path()); ok {
		return g.ForFile[protocol.URIFromPath(virtual)]
	}
	return nil
}

// A goneFile is the materialized view of a .gone source or of a virtual
// generated file. It is never saved to disk, so SameContentsOnDisk is false
// and it takes no part in overlays sent to go/packages (the manifest itself
// provides the go list overlay).
type goneFile struct {
	uri     protocol.DocumentURI
	content []byte
	modTime time.Time
	hash    file.Hash
}

func (f *goneFile) String() string              { return f.uri.Path() }
func (f *goneFile) URI() protocol.DocumentURI   { return f.uri }
func (f *goneFile) Content() ([]byte, error)    { return f.content, nil }
func (f *goneFile) ModTime() (time.Time, error) { return f.modTime, nil }
func (f *goneFile) Version() int32              { return 0 }
func (f *goneFile) SameContentsOnDisk() bool    { return false }
func (f *goneFile) Kind() file.Kind             { return file.Go }
func (f *goneFile) Identity() file.Identity {
	return file.Identity{URI: f.uri, Hash: f.hash}
}

// readGoneFile returns the materialized handle for a .gone URI, if the
// overlay manifest covers it.
func readGoneFile(uri protocol.DocumentURI) (file.Handle, bool) {
	return readMaterialized(uri, goneMaterializedPath)
}

// readGoneReplacement returns the materialized handle for a virtual generated
// .go URI, if the overlay manifest covers it.
func readGoneReplacement(uri protocol.DocumentURI) (file.Handle, bool) {
	return readMaterialized(uri, goneReplacementPath)
}

func readMaterialized(uri protocol.DocumentURI, lookup func(string) (string, bool)) (file.Handle, bool) {
	real, ok := lookup(uri.Path())
	if !ok {
		return nil, false
	}
	content, err := os.ReadFile(real)
	if err != nil {
		return nil, false
	}
	modTime := time.Time{}
	if fi, err := os.Stat(real); err == nil {
		modTime = fi.ModTime()
	}
	return &goneFile{
		uri:     uri,
		content: content,
		modTime: modTime,
		hash:    file.HashOf(content),
	}, true
}

// goneGeneratedNote returns, for a position of pgf in code the GONE
// toolchain generated, a note to append to a diagnostic message there, and
// "" for any other position.
//
// Generated declarations have no place in the .gone source: their
// diagnostics are reported at the entity they were generated for (at the
// start of the source, for toolchains that did not record it). They still
// matter (a generated
// method may clash with a user's field, a generated body may not compile),
// so they are kept, and the note names the declaration they belong to.
func goneGeneratedNote(pgf *parsego.File, pos token.Pos) string {
	if !pgf.Mapper.GoneGeneratedPos(pgf.Tok, pos) {
		return ""
	}
	header := ""
	for _, decl := range pgf.File.Decls {
		if decl.Pos() <= pos && pos <= decl.End() {
			if start, err := safetoken.Offset(pgf.Tok, decl.Pos()); err == nil && start <= len(pgf.Src) {
				line := pgf.Src[start:]
				if i := bytes.IndexByte(line, '\n'); i >= 0 {
					line = line[:i]
				}
				header = string(bytes.TrimSpace(bytes.TrimSuffix(line, []byte("{"))))
			}
			break
		}
	}
	const maxHeader = 80
	if len(header) > maxHeader {
		header = header[:maxHeader] + "..."
	}
	if header == "" {
		return " (in generated code)"
	}
	return fmt.Sprintf(" (in generated code: %s)", header)
}

// goneGeneratedPos reports whether pos, a position of pkg's file set, lies in
// code the GONE toolchain generated for one of pkg's .gone sources.
func goneGeneratedPos(pkg *Package, pos token.Pos) bool {
	tf := pkg.FileSet().File(pos)
	if tf == nil {
		return false
	}
	for _, pgf := range pkg.CompiledGoFiles() {
		// The analyzer may have re-parsed the file: match by name, and
		// carry the offset over.
		if pgf.Tok == tf || pgf.Tok.Name() == tf.Name() {
			p, err := safetoken.Pos(pgf.Tok, int(pos)-tf.Base())
			return err == nil && pgf.Mapper.GoneGeneratedPos(pgf.Tok, p)
		}
	}
	return false
}
