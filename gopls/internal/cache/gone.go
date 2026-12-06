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
// gopls reads that manifest from the path in $GONE_OVERLAY, and when asked
// for a .gone file it answers with the materialized Go text instead. The
// position mapping back to the .gone source comes from the //line directives
// the materializer writes, so token.File already reports .gone coordinates.
//
// The overlay is read once per process; the extension restarts gonepls (or
// the driver rewrites the manifest and the next snapshot re-reads the files
// from disk) after regenerating.

package cache

import (
	"encoding/json"
	"os"
	"sync"
	"time"

	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
)

// goneOverlayFile is the driver's overlay manifest.
type goneOverlayFile struct {
	Replace map[string]string `json:"Replace"` // virtual .go path -> materialized file
	Gone    map[string]string `json:"Gone"`    // .gone path -> virtual .go path
}

var (
	goneOnce  sync.Once
	goneFiles map[string]string // .gone path -> materialized .go file on disk
)

// goneMaterializedPath reports the materialized Go file for a .gone path.
func goneMaterializedPath(path string) (string, bool) {
	goneOnce.Do(func() {
		name := os.Getenv("GONE_OVERLAY")
		if name == "" {
			return
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return
		}
		var ov goneOverlayFile
		if err := json.Unmarshal(data, &ov); err != nil {
			return
		}
		files := make(map[string]string, len(ov.Gone))
		for gone, virtual := range ov.Gone {
			if real, ok := ov.Replace[virtual]; ok {
				files[gone] = real
			}
		}
		goneFiles = files
	})
	if goneFiles == nil {
		return "", false
	}
	real, ok := goneFiles[path]
	return real, ok
}

// A goneFile is the materialized view of a .gone source. It is never saved
// to disk, so SameContentsOnDisk is false and it takes no part in overlays
// sent to go/packages.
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
	real, ok := goneMaterializedPath(uri.Path())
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
