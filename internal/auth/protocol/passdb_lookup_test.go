package protocol

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// lookupPassdb answers from a map and records the values it was asked with.
type lookupPassdb struct {
	answers map[string]*PassdbAnswer
	err     error
	asked   sqlvars.Vars
}

func (p *lookupPassdb) Authenticate(*Request) (Result, error) { return ResultNext, nil }

func (p *lookupPassdb) LookupPassdb(name string, v sqlvars.Vars) (*PassdbAnswer, error) {
	p.asked = v
	return p.answers[name], p.err
}

// PASS answers the first passdb that knows the user, its scheme without the
// hash, a secret field by name only, and passes the login's values on.
func TestMaster_PassAnswersThePassdb(t *testing.T) {
	first := &lookupPassdb{answers: map[string]*PassdbAnswer{}}
	second := &lookupPassdb{answers: map[string]*PassdbAnswer{"alice": {Scheme: "SHA512-CRYPT", Fields: map[string]string{
		"proxy": "y", "pass": "backend-secret", "api_token": "t0k", "nologin": "y", "user": "alice"}}}}
	dial := startMaster(t, &stubIteratorUserdb{}, WithMasterPassdbs([]Passdb{verifyOnlyPassdb{}, first, second}))
	c, r := dial()
	readMasterHandshake(t, r)

	send(t, c, "PASS\t7\talice\tservice=pop3\trip=192.0.2.1\tlip=192.0.2.2")
	got := readLine(t, r)
	want := "PASS\t7\talice\tpassword={SHA512-CRYPT}\tapi_token=\tnologin=y\tpass=\tproxy=y"
	if got != want {
		t.Errorf("response\n %q\nwant\n %q", got, want)
	}
	if v := second.asked; v.Service != "pop3" || v.RemoteIP != "192.0.2.1" || v.LocalIP != "192.0.2.2" {
		t.Errorf("passdb asked with %+v", v)
	}
	send(t, c, "PASS\t8\tnobody")
	if got := readLine(t, r); got != "NOTFOUND\t8" {
		t.Errorf("unknown user: %q", got)
	}
	send(t, c, "PASS\t9")
	if got := readLine(t, r); !strings.HasPrefix(got, "FAIL\t9\treason=PASS requires") {
		t.Errorf("no user: %q", got)
	}
}

func TestMaster_PassPassesAPassdbError(t *testing.T) {
	broken := &lookupPassdb{err: errors.New("db down")}
	dial := startMaster(t, &stubIteratorUserdb{}, WithMasterPassdbs([]Passdb{broken}))
	c, r := dial()
	readMasterHandshake(t, r)
	send(t, c, "PASS\t3\talice")
	if got := readLine(t, r); got != "FAIL\t3\treason=db down" {
		t.Errorf("response = %q", got)
	}
}

type verifyOnlyPassdb struct{}

func (verifyOnlyPassdb) Authenticate(*Request) (Result, error) { return ResultNext, nil }

func TestSecretField(t *testing.T) {
	for name, want := range map[string]bool{
		"pass": true, "password": true, "nopassword": true, "client_secret": true, "API_TOKEN": true, "user_key": true,
		"proxy": false, "host": false, "nologin": false, "allow_nets": false, "passive": false,
	} {
		if got := SecretField(name); got != want {
			t.Errorf("SecretField(%q) = %v, want %v", name, got, want)
		}
	}
}

// CACHE-STATUS splits the entries into positive and negative, and a reset
// zeroes the counters without touching the entries.
func TestMaster_CacheStatus(t *testing.T) {
	cache := NewCache(1<<20, time.Minute, time.Minute)
	cache.Insert(MakeCacheKey("imap", "alice"), "alice", "p", ResultOK, NewFields())
	cache.InsertFail(MakeCacheKey("imap", "bob"), "bob", "q", NewFields(), false)
	cache.Lookup(MakeCacheKey("imap", "alice"), "p")
	cache.Lookup(MakeCacheKey("imap", "carol"), "p")
	dial := startMaster(t, &stubIteratorUserdb{}, WithMasterCache(cache))
	c, r := dial()
	readMasterHandshake(t, r)

	send(t, c, "CACHE-STATUS\t4\treset")
	got := readLine(t, r)
	host, _ := os.Hostname()
	for _, want := range []string{"OK\t4\tpod=" + host + "\thits=1\tmisses=1\tpos_entries=1\tneg_entries=1\t", "\tmax_size=1048576"} {
		if !strings.Contains(got, want) {
			t.Errorf("response %q lacks %q", got, want)
		}
	}
	send(t, c, "CACHE-STATUS\t5")
	if got := readLine(t, r); !strings.HasPrefix(got, "OK\t5\tpod="+host+"\thits=0\tmisses=0\tpos_entries=1\tneg_entries=1\t") {
		t.Errorf("after reset: %q", got)
	}
}

func TestMaster_CacheStatusWithoutACache(t *testing.T) {
	dial := startMaster(t, &stubIteratorUserdb{})
	c, r := dial()
	readMasterHandshake(t, r)
	send(t, c, "CACHE-STATUS\t2")
	if got := readLine(t, r); got != "FAIL\t2\treason=no cache configured" {
		t.Errorf("response = %q", got)
	}
}
