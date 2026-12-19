package authclient_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

type answerPassdb map[string]*protocol.PassdbAnswer

func (answerPassdb) Authenticate(*protocol.Request) (protocol.Result, error) {
	return protocol.ResultNext, nil
}

func (a answerPassdb) LookupPassdb(name string, _ sqlvars.Vars) (*protocol.PassdbAnswer, error) {
	return a[name], nil
}

// PassdbLookup reads the scheme, the fields in order and a hidden one as such;
// an unknown user is nil.
func TestClient_PassdbLookup(t *testing.T) {
	db := answerPassdb{"alice": {Scheme: "BLF-CRYPT", Fields: map[string]string{"proxy": "y", "pass": "secret", "host": "a\tb"}}}
	c := dial(t, spawnMaster(t, &stubIteratorUserdb{}, protocol.WithMasterPassdbs([]protocol.Passdb{db})))
	a, err := c.PassdbLookup(context.Background(), "alice", "imap", "192.0.2.1", "")
	if err != nil || a == nil {
		t.Fatalf("alice: %+v %v", a, err)
	}
	want := []authclient.PassdbField{{Key: "host", Value: "a\tb"}, {Key: "pass", Hidden: true}, {Key: "proxy", Value: "y"}}
	if a.User != "alice" || a.Password != "{BLF-CRYPT}" || len(a.Fields) != 3 {
		t.Fatalf("alice: %+v", a)
	}
	for i, f := range want {
		if a.Fields[i] != f {
			t.Errorf("field %d = %+v, want %+v", i, a.Fields[i], f)
		}
	}
	if a, err := c.PassdbLookup(context.Background(), "nobody", "", "", ""); a != nil || err != nil {
		t.Errorf("unknown: %+v %v", a, err)
	}
}

func TestClient_CacheStatus(t *testing.T) {
	cache := protocol.NewCache(1<<20, time.Minute, time.Minute)
	cache.Insert(protocol.MakeCacheKey("imap", "alice"), "alice", "p", protocol.ResultOK, protocol.NewFields())
	cache.Lookup(protocol.MakeCacheKey("imap", "alice"), "p")
	c := dial(t, spawnMaster(t, &stubIteratorUserdb{}, protocol.WithMasterCache(cache)))
	st, err := c.CacheStatus(context.Background(), true)
	if err != nil || st.Hits != 1 || st.PosEntries != 1 || st.MaxSize != 1<<20 || st.UsedSize <= 0 {
		t.Fatalf("status %+v %v", st, err)
	}
	if st, _ := c.CacheStatus(context.Background(), false); st.Hits != 0 || st.PosEntries != 1 {
		t.Errorf("after reset %+v", st)
	}
	none := dial(t, spawnMaster(t, &stubIteratorUserdb{}))
	if _, err := none.CacheStatus(context.Background(), false); err == nil || !strings.Contains(err.Error(), "no cache configured") {
		t.Errorf("no cache: %v", err)
	}
}
