package mailbox

import "strings"

// MatchPattern is the RFC 9051 6.3.9 wildcard match.
//
// Case-sensitive, except that INBOX is matched case-insensitively -- the one
// name RFC 9051 5.1 says is. Folding everything would have been a quiet
// behaviour change riding in with the rewrite: mailbox names are
// case-sensitive here and ValidateFolderName says so, so LIST "" "work" must
// not return "Work".
//
// LIST and the admin query's MAILBOX read a pattern by it, so one pattern
// names the same folders in both.
//
// sep == 0 makes "%" equivalent to "*": with no hierarchy separator there is no
// level for it to stop at.
func MatchPattern(name, pattern string, sep byte) bool {
	if strings.EqualFold(name, "INBOX") && strings.EqualFold(pattern, "INBOX") {
		return true
	}

	var match func(n, p int) bool
	match = func(n, p int) bool {
		for p < len(pattern) {
			switch pattern[p] {
			case '*':
				// Spans everything, including separators.
				for i := n; i <= len(name); i++ {
					if match(i, p+1) {
						return true
					}
				}
				return false
			case '%':
				// Stops at the separator: try every split up to the next one.
				for i := n; i <= len(name); i++ {
					if i > n && sep != 0 && name[i-1] == sep {
						break
					}
					if match(i, p+1) {
						return true
					}
				}
				return false
			default:
				if n >= len(name) || name[n] != pattern[p] {
					return false
				}
				n++
				p++
			}
		}
		return n == len(name)
	}
	return match(0, 0)
}
