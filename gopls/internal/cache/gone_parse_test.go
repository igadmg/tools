// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
)

// TestParseGoImplGone verifies that a .gone handle, whose content is the Go
// text the GONE toolchain materialized, parses through the import-only path.
//
// A package checked for import only (checkPackageForImport) still names the
// .gone sources of its dependencies; rejecting them there left every import of
// such a package missing and broke navigation to its symbols.
func TestParseGoImplGone(t *testing.T) {
	content := []byte("package p\n\nfunc F() {}\n")
	uri := protocol.URIFromPath("/gone/p/x.gone")
	fh := &goneFile{uri: uri, content: content, hash: file.HashOf(content)}

	pgf, err := parseGoImpl(context.Background(), token.NewFileSet(), fh, parser.ParseComments, false)
	if err != nil {
		t.Fatalf("parseGoImpl(.gone): %v", err)
	}
	if pgf.File == nil || pgf.File.Name.Name != "p" {
		t.Fatalf("parseGoImpl(.gone) returned %v, want package p", pgf.File)
	}

	// Files of an unrelated extension are still refused.
	bad := &goneFile{uri: protocol.URIFromPath("/gone/p/x.txt"), content: content, hash: file.HashOf(content)}
	if _, err := parseGoImpl(context.Background(), token.NewFileSet(), bad, parser.ParseComments, false); err == nil || !strings.Contains(err.Error(), "non-Go file") {
		t.Fatalf("parseGoImpl(.txt) = %v, want a non-Go file error", err)
	}
}
