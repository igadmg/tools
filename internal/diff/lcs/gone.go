// Copyright 2026 The GONE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package lcs

// DiffLinesLimit is DiffLines with an explicit bound on the number of
// differences the algorithm considers. DiffLines gives up after a fixed
// number, which is too small for two texts that differ throughout (a
// materialized .gone file is one); a larger limit lets the alignment resync
// after a large insertion instead of leaving the rest unmatched.
func DiffLinesLimit(a, b []string, limit int) []Diff {
	diffs, _ := compute(linesSeqs{a, b}, twosided, limit)
	return diffs
}
