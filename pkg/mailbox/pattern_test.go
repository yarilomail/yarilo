package mailbox

import "testing"

// One pattern names the same folders for LIST and for the admin query's
// MAILBOX: "*" spans levels, "%" stops at the separator, INBOX alone folds.
func TestMatchPattern(t *testing.T) {
	for _, tc := range []struct {
		name, pattern string
		sep           byte
		want          bool
	}{
		{"INBOX", "INBOX", '/', true},
		{"INBOX", "inbox", '/', true},
		{"Work", "work", '/', false},
		{"Archive/2024/q1", "Archive/*", '/', true},
		{"Archive/2024/q1", "Archive/%", '/', false},
		{"Archive/2024", "Archive/%", '/', true},
		{"Archive/2024/q1", "Archive/%/q1", '/', true},
		{"Archive.2024.q1", "Archive.%", '.', false},
		{"Archive/2024/q1", "Archive/%", 0, true},
		{"Sent", "S*t", '/', true},
		{"Sent", "S%t", '/', true},
		{"Sent", "", '/', false},
		{"", "*", '/', true},
		{"Drafts", "Draft", '/', false},
	} {
		if got := MatchPattern(tc.name, tc.pattern, tc.sep); got != tc.want {
			t.Errorf("MatchPattern(%q, %q, %q) = %v, want %v", tc.name, tc.pattern, tc.sep, got, tc.want)
		}
	}
}
