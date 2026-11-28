// Package osfs provides helpers for converting between Unix-style absfs paths
// and native OS paths. All absfs filesystems use Unix-style forward slash paths
// for consistency and composability. The osfs package provides conversion helpers
// for interacting with native filesystem APIs.
//
// # Path Conventions
//
// absfs paths use Unix-style conventions regardless of the host OS:
//   - Forward slashes: /foo/bar
//   - Drive letters (Windows): /c/Users/foo (lowercase)
//   - UNC paths (Windows): //server/share/path
//   - No drive = current drive: /foo resolves using cwd's drive
//
// # Windows Examples
//
//	OSFromNative("C:\\Users\\foo") → "/c/Users/foo"
//	OSFromNative("\\\\server\\share") → "//server/share"
//	OSToNative("/c/Users/foo") → "C:\\Users\\foo"
//	OSToNative("//server/share") → "\\\\server\\share"
//
// # Unix Examples
//
// On Unix systems, OSToNative and OSFromNative are effectively no-ops since
// Unix already uses forward slashes. Drive letter functions return empty
// strings and pass through paths unchanged.
package fstree

// OSToNative converts a Unix-style absfs path to an OS-native path.
//
// On Windows:
//   - "/c/foo/bar" → "C:\foo\bar"
//   - "//server/share/path" → "\\server\share\path"
//   - "/foo/bar" → "\foo\bar" (no drive, relative to current drive root)
//
// On Unix: returns the path unchanged (no-op).
func OSToNative(path string) string {
	return toNative(path)
}

// OSFromNative converts an OS-native path to a Unix-style absfs path.
//
// On Windows:
//   - "C:\foo\bar" → "/c/foo/bar"
//   - "\\server\share\path" → "//server/share/path"
//   - "\foo\bar" → "/foo/bar"
//
// On Unix: returns the path unchanged (no-op).
func OSFromNative(path string) string {
	return fromNative(path)
}

// OSSplitDrive extracts the drive letter from a Unix-style absfs path.
// Returns the drive letter (lowercase, without colon) and the remaining path.
//
// Examples:
//
//	OSSplitDrive("/c/foo") → ("c", "/foo")
//	OSSplitDrive("/C/foo") → ("c", "/foo")  // normalized to lowercase
//	OSSplitDrive("/foo") → ("", "/foo")      // no drive
//	OSSplitDrive("//server/share") → ("", "//server/share")  // UNC, no drive
//	OSSplitDrive("foo/bar") → ("", "foo/bar")  // relative path
func OSSplitDrive(path string) (drive, rest string) {
	return splitDrive(path)
}

// OSJoinDrive combines a drive letter with a path to create a Unix-style absfs path.
//
// Examples:
//
//	OSJoinDrive("c", "/foo") → "/c/foo"
//	OSJoinDrive("C", "/foo") → "/c/foo"  // normalized to lowercase
//	OSJoinDrive("", "/foo") → "/foo"      // no drive
//	OSJoinDrive("c", "foo") → "/c/foo"    // ensures leading slash
func OSJoinDrive(drive, path string) string {
	return joinDrive(drive, path)
}

// OSGetDrive returns just the drive letter from a Unix-style absfs path.
// Returns empty string if path has no drive letter.
//
// Examples:
//
//	OSGetDrive("/c/foo") → "c"
//	OSGetDrive("/foo") → ""
//	OSGetDrive("//server/share") → ""
func OSGetDrive(path string) string {
	drive, _ := splitDrive(path)
	return drive
}

// OSSetDrive returns the path with its drive letter changed (or added).
// If the path already has a drive, it is replaced. If not, one is added.
//
// Examples:
//
//	OSSetDrive("/c/foo", "d") → "/d/foo"
//	OSSetDrive("/foo", "c") → "/c/foo"
//	OSSetDrive("foo", "c") → "/c/foo"
func OSSetDrive(path, drive string) string {
	return setDrive(path, drive)
}

// OSStripDrive removes the drive prefix from a Unix-style absfs path.
//
// Examples:
//
//	OSStripDrive("/c/foo") → "/foo"
//	OSStripDrive("/foo") → "/foo"  // no change
//	OSStripDrive("//server/share/path") → "//server/share/path"  // UNC unchanged
func OSStripDrive(path string) string {
	_, rest := splitDrive(path)
	return rest
}

// OSIsUNC returns true if the path is a UNC-style path (//server/share).
//
// Examples:
//
//	OSIsUNC("//server/share") → true
//	OSIsUNC("//server/share/path") → true
//	OSIsUNC("/c/foo") → false
//	OSIsUNC("/foo") → false
func OSIsUNC(path string) bool {
	return isUNC(path)
}

// OSSplitUNC splits a UNC path into server, share, and remaining path components.
// Returns empty strings if the path is not a valid UNC path.
//
// Examples:
//
//	OSSplitUNC("//server/share/foo/bar") → ("server", "share", "/foo/bar")
//	OSSplitUNC("//server/share") → ("server", "share", "/")
//	OSSplitUNC("/c/foo") → ("", "", "")  // not UNC
func OSSplitUNC(path string) (server, share, rest string) {
	return splitUNC(path)
}

// OSJoinUNC creates a UNC path from server, share, and path components.
//
// Examples:
//
//	OSJoinUNC("server", "share", "/foo") → "//server/share/foo"
//	OSJoinUNC("server", "share", "/") → "//server/share"
//	OSJoinUNC("server", "share", "") → "//server/share"
func OSJoinUNC(server, share, path string) string {
	return joinUNC(server, share, path)
}

// OSValidatePath checks if a path is valid for the current OS.
// Returns nil if valid, or an error describing the issue.
//
// On Windows, checks for:
//   - Reserved device names (CON, PRN, NUL, etc.)
//   - Invalid characters (< > : " | ? *)
//   - Trailing spaces or periods in path components
//
// On Unix: most paths are valid, only checks for null bytes.
func OSValidatePath(path string) error {
	return validatePath(path)
}

// OSIsReservedName returns true if name is a reserved device name on Windows.
// Always returns false on Unix.
//
// Reserved names (case-insensitive): CON, PRN, AUX, NUL, COM1-COM9, LPT1-LPT9
//
// Examples:
//
//	OSIsReservedName("CON") → true (Windows), false (Unix)
//	OSIsReservedName("con.txt") → true (Windows), false (Unix)
//	OSIsReservedName("config") → false
func OSIsReservedName(name string) bool {
	return isReservedName(name)
}
