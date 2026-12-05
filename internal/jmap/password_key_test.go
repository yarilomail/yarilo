package jmap

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// passwordJMAP is one backend process under user_key: password over home,
// with its own key ring, so its cache starts cold.
func passwordJMAP(t *testing.T, home string) *Server { return passwordJMAPWith(t, home, nil) }

func passwordJMAPWith(t *testing.T, home string, ftsOpts *FTS) *Server {
	t.Helper()
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 2})})
	info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}
	locker := &testLocker{}
	return New(Options{
		Trust:     ResolveTrust(false, true, []*net.IPNet{mustCIDR(t, "192.0.2.0/24")}),
		Limits:    testLimits(),
		UploadTTL: time.Hour,
		FTS:       ftsOpts,
		Storage: &Storage{
			Mailbox:     maildir.New(maildir.WithCrypt(layer)),
			Index:       file.New(file.WithLocker(locker)),
			ResolveUser: func(string) (*mailbox.UserInfo, error) { c := *info; return &c, nil },
			Locker:      locker,
			Crypt:       layer,
		},
	})
}

// getBody runs Email/get for id's text body, with password in the contract
// header when one is given, and answers the method response's name and args.
func getBody(t *testing.T, s *Server, id, password string) (string, map[string]any) {
	t.Helper()
	r := apiRequest(`{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[["Email/get",{"accountId":"` + testAccount +
		`","ids":["` + id + `"],"properties":["id","bodyValues"],"fetchAllBodyValues":true},"c0"]]}`)
	if password != "" {
		r.Header.Set(jmapcore.HdrPassword, base64.StdEncoding.EncodeToString([]byte(password)))
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var resp struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var name string
	var args map[string]any
	json.Unmarshal(resp.MethodResponses[0][0], &name) //nolint:errcheck
	json.Unmarshal(resp.MethodResponses[0][1], &args) //nolint:errcheck
	return name, args
}

// Under user_key: password a JMAP request opens the user's key with the
// password jmap-login passes, and reads the body; one without it answers
// serverUnavailable "message key locked", not notFound, which would have the
// client drop the message (MAILCRYPT §14.4).
func TestPasswordModeJMAP(t *testing.T) {
	home := t.TempDir()
	first := passwordJMAP(t, home)
	h, err := first.opts.Storage.open(testUser, "s", []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	raw := "Subject: sealed\r\n\r\nthe body\r\n"
	saved, err := h.ops.Save(h.mbox, "INBOX", nil, mailops.SaveRequest{Body: strings.NewReader(raw), Size: int64(len(raw))})
	if err != nil {
		t.Fatal(err)
	}
	h.close()
	id := hex.EncodeToString(saved.Meta.GUID[:])

	name, args := getBody(t, passwordJMAP(t, home), id, "")
	if name != "error" || args["type"] != string(jmapcore.ErrServerUnavailable) ||
		!strings.Contains(args["description"].(string), "message key locked") {
		t.Fatalf("Email/get without the password: %s %v", name, args)
	}

	w := httptest.NewRecorder()
	passwordJMAP(t, home).Handler().ServeHTTP(w, downloadRequest("/jmap/download/"+testAccount+"/"+id+"/m.eml"))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "message key locked") {
		t.Fatalf("a download without the password: %d %s", w.Code, w.Body)
	}

	name, args = getBody(t, passwordJMAP(t, home), id, "pw")
	if name != "Email/get" || !strings.Contains(strings.Join(bodyValueTexts(args), ""), "the body") {
		t.Fatalf("Email/get with the password: %s %v", name, args)
	}
}

func bodyValueTexts(args map[string]any) []string {
	var out []string
	list, _ := args["list"].([]any)
	for _, e := range list {
		em, _ := e.(map[string]any)
		bv, _ := em["bodyValues"].(map[string]any)
		for _, v := range bv {
			if m, ok := v.(map[string]any); ok {
				s, _ := m["value"].(string)
				out = append(out, s)
			}
		}
	}
	return out
}

// queryText runs Email/query with a text filter and answers the ids, or the
// method error's type.
func queryText(t *testing.T, s *Server, text, password string) ([]string, string) {
	t.Helper()
	r := apiRequest(`{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[["Email/query",{"accountId":"` + testAccount +
		`","filter":{"text":"` + text + `"}},"c0"]]}`)
	if password != "" {
		r.Header.Set(jmapcore.HdrPassword, base64.StdEncoding.EncodeToString([]byte(password)))
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var resp struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var name string
	var args map[string]any
	json.Unmarshal(resp.MethodResponses[0][0], &name) //nolint:errcheck
	json.Unmarshal(resp.MethodResponses[0][1], &args) //nolint:errcheck
	if name == "error" {
		typ, _ := args["type"].(string)
		return nil, typ
	}
	var ids []string
	for _, v := range args["ids"].([]any) {
		ids = append(ids, v.(string))
	}
	return ids, ""
}

// Under user_key: password a text filter is answered by reading the mail in
// the request, complete whether nothing was indexed or part of the folder was
// indexed before the mode; without the password it is serverUnavailable, not
// a partial answer (owner, 2026-12-05; MAILCRYPT §14.4).
func TestPasswordModeQueryScans(t *testing.T) {
	chain, err := language.NewMultiChain([]string{"english"}, nil, nil, language.DefaultTokenMaxLen, language.DefaultAddressMaxLen, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		stub *stubFTS
	}{
		{"nothing indexed", &stubFTS{}},
		{"part indexed before", &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			ftsOpts := &FTS{Client: tc.stub, Chain: chain, MaxConns: 2, MaxFolders: 8}
			s := passwordJMAPWith(t, home, ftsOpts)
			h, err := s.opts.Storage.open(testUser, "s", []byte("pw"))
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, body := range []string{"a needle here", "nothing", "another needle"} {
				raw := "Subject: s\r\n\r\n" + body + "\r\n"
				saved, err := h.ops.Save(h.mbox, "INBOX", nil, mailops.SaveRequest{Body: strings.NewReader(raw), Size: int64(len(raw))})
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(body, "needle") {
					want = append(want, hex.EncodeToString(saved.Meta.GUID[:]))
				}
			}
			h.close()

			ids, merr := queryText(t, passwordJMAPWith(t, home, ftsOpts), "needle", "pw")
			sort.Strings(ids)
			sort.Strings(want)
			if merr != "" || !slices.Equal(ids, want) {
				t.Fatalf("Email/query with the password: %v %s, want %v", ids, merr, want)
			}
			if _, merr := queryText(t, passwordJMAPWith(t, home, ftsOpts), "needle", ""); merr != string(jmapcore.ErrServerUnavailable) {
				t.Fatalf("Email/query without the password: %s, want serverUnavailable", merr)
			}
		})
	}
}
