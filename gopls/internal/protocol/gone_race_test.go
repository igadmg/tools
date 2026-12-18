// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build race

package protocol_test

// The race detector slows the alignment down an order of magnitude: timing
// checks are skipped under it.
const goneRaceEnabled = true
