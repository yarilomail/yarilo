package static

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// The shared credential answers its scheme for every accepted user, and the
// passdb-side fields rendered for that user; userdb_ fields stay out.
func TestLookupPassdbAnswersTheSharedCredential(t *testing.T) {
	db, err := New(Config{Password: "s3cret", DefaultScheme: "PLAIN",
		Fields: map[string]string{"host": "%d.backend", "userdb_home": "/h/%u"}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := db.LookupPassdb("alice@a.test", sqlvars.Vars{})
	if err != nil || a == nil || a.Scheme != "PLAIN" || a.Fields["host"] != "a.test.backend" || a.Fields["userdb_home"] != "" {
		t.Fatalf("answer %+v %v", a, err)
	}
	np, err := New(Config{Nopassword: true})
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := np.LookupPassdb("bob", sqlvars.Vars{}); a == nil || a.Scheme != "" || a.Fields["nopassword"] != "y" {
		t.Errorf("nopassword: %+v", a)
	}
	f, err := New(Config{Password: "{PLAIN}x", UsernameFilter: protocol.ParseUsernameFilter("*@a.test")})
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := f.LookupPassdb("bob@b.test", sqlvars.Vars{}); a != nil {
		t.Errorf("filtered name answered %+v", a)
	}
}
