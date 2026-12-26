package imap

import "testing"

// SORT by an address header reads the local part of the first address; a
// header the address parser refuses still sorts, by the local part of its
// first bracketed address, or by the header itself when there is none.
func TestAddrMailboxSortsAHeaderTheParserRefuses(t *testing.T) {
	for _, tc := range []struct{ header, want string }{
		{"John Doe <zeta@x.test>", "zeta"},
		{"zeta@x.test, alpha@x.test", "zeta"},
		{`"unterminated <alpha@x.test>`, "alpha"},
		{"broken <beta@x.test", "beta"},
		{"no address here", "no address here"},
		{"", ""},
	} {
		if got := addrMailbox(tc.header); got != tc.want {
			t.Errorf("addrMailbox(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
}
