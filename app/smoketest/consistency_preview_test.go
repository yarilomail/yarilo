package main

import "testing"

// The PREVIEW reading as a client gets it: imapClient.cmd joins a literal's
// bytes onto its line, so a literal arrives as "{n}" followed by the text.
func TestFetchPreview(t *testing.T) {
	for _, c := range []struct {
		name, in, want string
		isNil          bool
	}{
		{"nil", `* 1 FETCH (UID 7 PREVIEW NIL)`, "", true},
		{"quoted", `* 1 FETCH (UID 7 PREVIEW "preview probe fish & chips")`, "preview probe fish & chips", false},
		{"empty is not nil", `* 1 FETCH (UID 7 PREVIEW "")`, "", false},
		{"escaped quote", `* 1 FETCH (UID 7 PREVIEW "say \"hi\" \\ now")`, `say "hi" \ now`, false},
		{"literal", "* 1 FETCH (UID 7 PREVIEW {10}café à l)", "café à l", false},
		{"followed by another item", `* 1 FETCH (PREVIEW "x y" UID 7)`, "x y", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, isNil, err := fetchPreview(c.in)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want || isNil != c.isNil {
				t.Errorf("got %q nil=%v, want %q nil=%v", got, isNil, c.want, c.isNil)
			}
		})
	}
	for _, bad := range []string{`* 1 FETCH (UID 7)`, `* 1 FETCH (PREVIEW "open`, `* 1 FETCH (PREVIEW {99}short)`} {
		if _, _, err := fetchPreview(bad); err == nil {
			t.Errorf("%q read without an error", bad)
		}
	}
}
