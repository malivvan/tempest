// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build loong64 && gc && !purego

package blake2b

//go:noescape
func hashBlocksVX(h *[8]uint64, c *[2]uint64, flag uint64, blocks []byte)

// useLSX reports whether the LSX vector implementation is enabled. The parent
// package sets it from its detected features.
var useLSX bool

// SetLSX records whether LSX is available.
func SetLSX(on bool) { useLSX = on }

func hashBlocks(h *[8]uint64, c *[2]uint64, flag uint64, blocks []byte) {
	if useLSX {
		hashBlocksVX(h, c, flag, blocks)
	} else {
		hashBlocksGeneric(h, c, flag, blocks)
	}
}
