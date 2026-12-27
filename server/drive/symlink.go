package drive

import (
	"strings"
	"unicode/utf8"
)

// ConfinedLink checks a virtual link pathname and the exact bytes returned by
// READLINK. Never clean the target: x/../y may cross a link at x. Upward
// components are allowed only before any ordinary component, with at least
// one ordinary component following. No host lookup is involved.
func ConfinedLink(link, target string) bool {
	if !validPath(link) || link == "/" || len(target) > 1024 || !utf8.ValidString(target) || strings.ContainsRune(target, 0) {
		return false
	}
	depth := strings.Count(link, "/") - 1
	named := false
	for _, part := range strings.Split(target, "/") {
		switch part {
		case "", ".":
			return false
		case "..":
			if named || depth == 0 {
				return false
			}
			depth--
		default:
			if len(part) > 255 {
				return false
			}
			named = true
		}
	}
	return named
}

// The API can store opaque targets. A rename must neither make an opaque
// target visible to NFS nor turn an exposed target into an escaping one.
func canMoveLink(e Entry, from, to string) bool {
	return e.Kind != "symlink" || ConfinedLink(from, e.Target) == ConfinedLink(to, e.Target)
}
