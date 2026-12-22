//go:build windows

package journal

import "io/fs"

// checkPrivate does nothing on Windows, where a new directory takes its
// parent's ACL: %LocalAppData% is the user's own.
func checkPrivate(string, fs.FileInfo) error { return nil }
