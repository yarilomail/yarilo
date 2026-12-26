package imap

import "testing"

// The logout line fills %{name} from the session's values and leaves a name
// it does not know, or a lone %, as written.
func TestFormatLogoutMsg(t *testing.T) {
	vars := map[string]string{"user": "u@x", "in": "12", "out": "34"}
	for _, tc := range []struct{ format, want string }{
		{"Logged out in=%{in} out=%{out}", "Logged out in=12 out=34"},
		{"%{user}", "u@x"},
		{"%{nope} stays", "%{nope} stays"},
		{"100% done", "100% done"},
		{"open %{user", "open %{user"},
		{"", ""},
	} {
		if got := formatLogoutMsg(tc.format, vars); got != tc.want {
			t.Errorf("formatLogoutMsg(%q) = %q, want %q", tc.format, got, tc.want)
		}
	}
}
