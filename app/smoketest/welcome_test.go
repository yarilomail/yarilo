package main

import (
	"strings"
	"testing"
)

func TestWelcomeSeen(t *testing.T) {
	sel := func(n string) []string {
		return []string{"* FLAGS (\\Seen)", "* " + n + " EXISTS", "* OK [UIDVALIDITY 7] ok"}
	}
	fetch := func(uid, id string) []string {
		return []string{"* 1 FETCH (UID " + uid + " BODY[HEADER.FIELDS (MESSAGE-ID)] {40}", "Message-ID: " + id, "", ")"}
	}
	for _, tc := range []struct {
		name       string
		sel, fetch []string
		want       string
	}{
		{"the welcome", sel("1"), fetch("1", "<welcome.0a1b@d00001.test>"), ""},
		{"no message", sel("0"), nil, `"0" messages`},
		{"a second one", sel("2"), fetch("1", "<welcome.0a1b@d00001.test>"), `"2" messages`},
		{"another message", sel("1"), fetch("1", "<abc@x>"), "<abc@x>"},
		{"not UID 1", sel("1"), fetch("2", "<welcome.0a1b@d00001.test>"), `UID "2"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := welcomeSeen(tc.sel, tc.fetch)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
		})
	}
}
