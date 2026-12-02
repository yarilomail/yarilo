package client

import (
	"errors"
	"testing"
)

// The reply to VERIFY with userdb=: the named fields, the marker, then the
// record; a reply without the marker is a server from before the single
// exchange (#2724).
func TestParseVerifyUserdbResponse(t *testing.T) {
	v, err := parseVerifyUserdbResponse("OK\t7\tuser=alice@example.com\tsession=s1\tservice=lmtp\tuserdb=yes\thome=/srv/alice\tquota_rule=*:storage=1G")
	if err != nil {
		t.Fatal(err)
	}
	if v.Username != "alice@example.com" || v.SessionID != "s1" || v.Service != "lmtp" {
		t.Errorf("named fields %+v", v)
	}
	if v.Userdb.Username != "alice@example.com" || v.Userdb.Home != "/srv/alice" || len(v.Userdb.QuotaRules) != 1 {
		t.Errorf("record %+v", v.Userdb)
	}
	// A userdb field named like a VERIFY field stays in the record.
	v, err = parseVerifyUserdbResponse("OK\t7\tuser=a\tsession=s\tservice=lmtp\tuserdb=yes\tuser=b")
	if err != nil || v.Username != "a" || v.Userdb.Username != "a" {
		t.Errorf("record field after the marker took over the name: %+v %v", v, err)
	}

	for line, want := range map[string]error{
		"OK\t7\tuser=a\tsession=s\tservice=lmtp": ErrNoUserdbRecord,
		"NOTFOUND\t7":                            ErrUserNotFound,
		"FAIL\t7":                                ErrAuthFailed,
	} {
		if _, err := parseVerifyUserdbResponse(line); !errors.Is(err, want) {
			t.Errorf("%q: %v, want %v", line, err, want)
		}
	}
	_, err = parseVerifyUserdbResponse("FAIL\t7\treason=userdb: db down")
	var ue *UserdbError
	if !errors.As(err, &ue) || ue.Reason != "userdb: db down" {
		t.Errorf("userdb failure: %v", err)
	}
}
