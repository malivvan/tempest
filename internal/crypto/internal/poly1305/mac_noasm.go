// Copyright 2018 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// This module carries only the portable Poly1305 implementation, so the
// generic MAC is the one every platform uses.

package poly1305

type mac struct{ macGeneric }
