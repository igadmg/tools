// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Gonepls is gopls built for the GONE toolchain: a .gone source is served to
// the language server as the materialized Go text that `gone generate`
// produced, so diagnostics, completion and navigation land in the .gone file
// through the //line directives of the materializer.
//
// It is a separate command, so the stock gopls binary is unaffected.
package main

import (
	"golang.org/x/telemetry"
	"golang.org/x/tools/gopls/internal/cmd"
	versionpkg "golang.org/x/tools/gopls/internal/version"
)

var version = "" // if set by the linker, overrides the gopls version

func main() {
	versionpkg.VersionOverride = version

	// Do not report to the Go project's counters: this is a fork, and the
	// upload would attribute GONE usage to upstream gopls.
	telemetry.Start(telemetry.Config{
		ReportCrashes: false,
		Upload:        false,
	})

	cmd.Main()
}
