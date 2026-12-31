// pathargs.go — arguments that name a directory. On Windows a Git Bash
// (MSYS) terminal rewrites an argument that begins with a slash into a
// Windows path under its own installation before a native program sees
// it: /src arrives as C:/Program Files/Git/src. No directory anyone
// means begins with a drive letter, so the rewrite is named and refused
// here; the cure is the terminal's, MSYS_NO_PATHCONV=1.
package cli

import (
	"fmt"
	"regexp"
)

// drivePrefix is a Windows drive letter and its separator, at the start.
var drivePrefix = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// msysRewrote reports whether a directory argument reached banyan as a
// path the MSYS layer rewrote.
func msysRewrote(arg string) bool { return drivePrefix.MatchString(arg) }

// msysRefusal is the usage error for such an argument; what names the
// flag or position it came from.
func msysRefusal(what, arg string) error {
	return &usageError{fmt.Sprintf(
		"%s %q: a drive letter where a directory was meant: Git Bash rewrote the /path before banyan saw it; run with MSYS_NO_PATHCONV=1", what, arg)}
}
