// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// writeGoneManifest writes an overlay manifest that materializes the .gone
// source gonePath to virtual, and points GONE_OVERLAY at it.
func writeGoneManifest(t *testing.T, gonePath, virtual string) {
	t.Helper()
	dir := t.TempDir()
	real := filepath.Join(dir, "x.go")
	if err := os.WriteFile(real, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(goneOverlayFile{
		Replace: map[string]string{virtual: real},
		Gone:    map[string]string{gonePath: virtual},
	})
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(name, data, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GONE_OVERLAY", name)
}

// TestGoneFileLoadQuery guards the reload of an open .gone file. When its
// package must be reloaded, gopls loads the file with a file= query; go list
// does not know the .gone source (its package lists the virtual file), so a
// query of the .gone path found no package, the file lost its package for
// good, and every request on it failed with "no package metadata". The query
// names the virtual file.
func TestGoneFileLoadQuery(t *testing.T) {
	pkgDir := t.TempDir()
	gonePath := filepath.Join(pkgDir, "view.gone")
	virtual := filepath.Join(pkgDir, "zz_gone_materialized_0_view.go")
	writeGoneManifest(t, gonePath, virtual)

	if got := goneQueryPath(gonePath); got != virtual {
		t.Errorf("goneQueryPath(%s) = %s, want the virtual file %s", gonePath, got, virtual)
	}
	plain := filepath.Join(pkgDir, "layout.go")
	if got := goneQueryPath(plain); got != plain {
		t.Errorf("goneQueryPath(%s) = %s, want the path itself", plain, got)
	}
	other := filepath.Join(pkgDir, "other.gone")
	if got := goneQueryPath(other); got != other {
		t.Errorf("goneQueryPath(%s) = %s for a .gone file the manifest does not cover", other, got)
	}
}
