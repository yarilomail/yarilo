package protocol

import (
	"reflect"
	"testing"
	"time"
)

// Every userdb field lands where the session reads it: numbers parsed,
// booleans by the truthy set, lists appended, the 2.4 spellings beside ours,
// and anything unknown kept in Extra.
func TestAssignFieldPlacesEveryKey(t *testing.T) {
	info := &UserInfo{}
	for _, kv := range [][2]string{
		{"User", "alice@example.com"}, {"original_user", "Alice"}, {"master_user", "admin"},
		{"login_user", "alice"}, {"uid", "1001"}, {"gid", "1002"}, {"home", "/h/alice"},
		{"chroot", "/c"}, {"system_groups_user", "sg"}, {"groups", "a,b"}, {"groups", "c"},
		{"acl_user", "acl"}, {"acl_groups", "g1, g2"}, {"client_cert_present", "yes"},
		{"mail_volatile_path", "/v"}, {"mail_index_path", "/i"}, {"mail_control_path", "/ctl"},
		{"mail_alt_path", "/alt"}, {"mail_inbox_path", "/inbox"},
		{"mail_uid", "5000"}, {"mail_gid", "5001"}, {"mail_driver", "sdbox"},
		{"mail_attribute_dict", "file:~/attr"}, {"quota_rule", "*:storage=1G"},
		{"quota_rule", "Trash:storage=+100M"}, {"quota_over_flag", "TRUE"},
		{"allow_nets", "10.0.0.0/8,192.168.0.0/16"}, {"identity_aliases", "a@x b@x,c@x"},
		{"director_tag", "eu"}, {"nologin", "y"}, {"nodelay", "on"}, {"noauthenticate", "1"},
		{"pass_expired", "t"}, {"nopassword", "true"}, {"proxy", "yes"}, {"proxy_maybe", "no"},
		{"host", "10.1.1.1"}, {"port", "1143"}, {"destuser", "a"}, {"proxy_mech", "PLAIN"},
		{"proxy_timeout", "5s"}, {"proxy_redirect_reauth", "yes"}, {"proxy_nopipelining", "yes"},
		{"ssl", "yes"}, {"x_custom", "kept"},
	} {
		if err := AssignField(info, kv[0], kv[1]); err != nil {
			t.Fatalf("%s=%s: %v", kv[0], kv[1], err)
		}
	}
	for name, ok := range map[string]bool{
		"username":      info.Username == "alice@example.com",
		"original_user": info.OriginalUser == "Alice",
		"master_user":   info.MasterUser == "admin",
		"login_user":    info.LoginUser == "alice",
		"uid, gid":      info.UID == 1001 && info.GID == 1002,
		"home, chroot":  info.Home == "/h/alice" && info.Chroot == "/c",
		"groups":        reflect.DeepEqual(info.Groups, []string{"a", "b", "c"}),
		"acl":           info.ACLUser == "acl" && reflect.DeepEqual(info.ACLGroups, []string{"g1", "g2"}),
		"client cert":   info.ClientCertPresent,
		"2.4 dirs":      info.VolatileDir == "/v" && info.IndexDir == "/i" && info.ControlDir == "/ctl" && info.AltDir == "/alt",
		"inbox":         info.InboxPath == "/inbox",
		"mail ids":      info.MailUID == 5000 && info.MailGID == 5001,
		"driver":        info.MailboxFormat == "sdbox" && info.MailAttributeDict == "file:~/attr",
		"quota":         reflect.DeepEqual(info.QuotaRules, []string{"*:storage=1G", "Trash:storage=+100M"}) && info.QuotaOverFlag == "TRUE",
		"allow_nets":    reflect.DeepEqual(info.AllowNets, []string{"10.0.0.0/8", "192.168.0.0/16"}),
		"aliases":       reflect.DeepEqual(info.IdentityAliases, []string{"a@x", "b@x", "c@x"}),
		"flags":         info.NoLogin && info.NoDelay && info.NoAuthenticate && info.PassExpired && info.NoPassword,
		"proxy":         info.Proxy && !info.ProxyMaybe && info.Host == "10.1.1.1" && info.Port == 1143 && info.DestUser == "a",
		"proxy opts":    info.ProxyMech == "PLAIN" && info.ProxyTimeout == "5s" && info.ProxyRedirectReauth && info.ProxyNoPipelining && info.SSL == "yes",
		"director":      info.DirectorTag == "eu",
		"extra":         info.Extra["x_custom"] == "kept",
	} {
		if !ok {
			t.Errorf("%s not assigned: %+v", name, info)
		}
	}
}

// A number field that does not parse is an error, not a zero.
func TestAssignFieldRefusesABadNumber(t *testing.T) {
	for _, key := range []string{"uid", "gid", "mail_uid", "mail_gid", "port"} {
		if err := AssignField(&UserInfo{}, key, "x"); err == nil {
			t.Errorf("%s=x accepted", key)
		}
	}
	if err := AssignField(&UserInfo{}, "uid", "4294967296"); err == nil {
		t.Error("uid past 32 bits accepted")
	}
}

// mail_location gives the base path and its modifiers, unless the explicit
// fields came first.
func TestAssignFieldMailLocation(t *testing.T) {
	info := &UserInfo{}
	if err := AssignField(info, "mail", "maildir:~/Maildir:INDEX=/idx:CONTROL=/ctl:VOLATILEDIR=/vol:ALT=/alt"); err != nil {
		t.Fatal(err)
	}
	if info.MailPath != "~/Maildir" || info.IndexDir != "/idx" || info.ControlDir != "/ctl" ||
		info.VolatileDir != "/vol" || info.AltDir != "/alt" {
		t.Errorf("modifiers: %+v", info)
	}
	info = &UserInfo{}
	for _, kv := range [][2]string{{"mail_path", "/own"}, {"index_dir", "/own-idx"}, {"mail_location", "sdbox:/loc:INDEX=/idx"}} {
		if err := AssignField(info, kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	if info.MailPath != "/own" || info.IndexDir != "/own-idx" || info.MailLocation != "sdbox:/loc:INDEX=/idx" {
		t.Errorf("explicit fields lost to the location: %+v", info)
	}
}

// Values survive the wire: whatever escapeValue writes, unescapeValue reads
// back; an unknown escape and a trailing backslash are kept as they are.
func TestUnescapeValueReversesEscape(t *testing.T) {
	for _, v := range []string{"plain", "a\tb", "line\nnext", "nul\x00byte", `back\slash`, "\t\n\x00\\all"} {
		if got := unescapeValue(escapeValue(v)); got != v {
			t.Errorf("round trip of %q gave %q", v, got)
		}
	}
	for in, want := range map[string]string{`a\qb`: `a\qb`, `end\`: `end\`, `\\t`: `\t`} {
		if got := unescapeValue(in); got != want {
			t.Errorf("unescapeValue(%q) = %q, want %q", in, got, want)
		}
	}
}

// The server's mail path defaults fill what the userdb left empty, with ~,
// %h and the user's variables expanded; a value the userdb gave stays.
func TestMailPathDefaultsFillOnlyWhatIsMissing(t *testing.T) {
	s := NewServer(nil, WithDefaultMailPath("~/Maildir/%n"), WithDefaultInboxPath("%h/inbox/%d"))
	resp := &AuthResponse{Username: "alice@example.com", Home: "/h/alice", MailLoc: "maildir:/m/%u"}
	s.applyMailPathDefaults(resp)
	if resp.MailPath != "/h/alice/Maildir/alice" || resp.InboxPath != "/h/alice/inbox/example.com" || resp.MailLoc != "maildir:/m/alice@example.com" {
		t.Errorf("defaults: %+v", resp)
	}
	resp = &AuthResponse{Username: "alice@example.com", Home: "/h/alice", MailPath: "/own", InboxPath: "/own-inbox"}
	s.applyMailPathDefaults(resp)
	if resp.MailPath != "/own" || resp.InboxPath != "/own-inbox" {
		t.Errorf("a userdb value was replaced: %+v", resp)
	}
	none := &AuthResponse{Username: "alice@example.com", Home: "/h/alice"}
	NewServer(nil).applyMailPathDefaults(none)
	if none.MailPath != "" || none.InboxPath != "" {
		t.Errorf("no defaults set, yet %+v", none)
	}
}

// Remove drops one login entry and reports whether there was one, on both
// drivers; a nil cache removes nothing.
func TestCacheRemove(t *testing.T) {
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		c := mk(time.Hour, 0)
		key := MakeCacheKey("imap", "alice")
		c.Insert(key, "alice", "pw", ResultOK, nil)
		if !c.Remove(key) {
			t.Error("Remove of a present entry reported none")
		}
		if e, _ := c.Lookup(key, "pw"); e != nil {
			t.Errorf("entry still answers: %+v", e)
		}
		if c.Remove(key) {
			t.Error("second Remove reported an entry")
		}
	})
	var nilCache *Cache
	if nilCache.Remove("k") {
		t.Error("nil cache removed something")
	}
}
