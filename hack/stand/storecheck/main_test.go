package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const user = "u1@d.test"

// account makes a home with the given files and the API that answers for it.
func account(t *testing.T, format string, files []string, dump string) (string, func(...string) ([]byte, error)) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "d.test")
	home := filepath.Join(dir, user)
	for _, f := range append(files, format+"/x") {
		p := filepath.Join(home, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, func(args ...string) ([]byte, error) {
		if args[0] == "folder" {
			return []byte(`{"folders":["INBOX","Sent"],"not_created":["Sent"]}`), nil
		}
		if args[len(args)-1] == "Sent" {
			return nil, fmt.Errorf("folder not found")
		}
		if dump == "" {
			return nil, fmt.Errorf("refused")
		}
		return []byte(dump), nil
	}
}

func TestTheScanComparesTheIndexWithTheFiles(t *testing.T) {
	maildir := `{"uid_validity":7,"next_uid":3,"records":[{"uid":1,"filename":"a,S=1:2,","vsize":1},{"uid":2,"filename":"b,S=1:2,S","vsize":1}]}`
	sdbox := `{"uid_validity":7,"next_uid":3,"records":[{"uid":1,"filename":"1","vsize":1},{"uid":2,"filename":"2","vsize":1}]}`
	rows := map[string]struct {
		format string
		files  []string
		dump   string
		want   []string
	}{
		"maildir whole":         {"Maildir", []string{"Maildir/cur/a,S=1:2,S", "Maildir/new/b,S=1", "Maildir/tmp/c"}, maildir, nil},
		"maildir file gone":     {"Maildir", []string{"Maildir/cur/a,S=1:2,S"}, maildir, []string{"uid 2: in the index, no file b,S=1"}},
		"maildir file unknown":  {"Maildir", []string{"Maildir/cur/a,S=1:2,", "Maildir/cur/b,S=1:2,", "Maildir/.Sent/cur/c:2,"}, maildir, []string{"file c is in no folder's index"}},
		"sdbox whole":           {"sdbox", []string{"sdbox/mailboxes/INBOX/dbox-Mails/u.1", "sdbox/mailboxes/INBOX/dbox-Mails/u.2"}, sdbox, nil},
		"sdbox in other folder": {"sdbox", []string{"sdbox/mailboxes/INBOX/dbox-Mails/u.1", "sdbox/mailboxes/Sent/dbox-Mails/u.2"}, sdbox, []string{"no file INBOX/2", "file Sent/2"}},
		"nfs file left":         {"mdbox", []string{"index/.nfs000a"}, sdbox, []string{"left on the disk: index/.nfs000a"}},
		"no answer":             {"mdbox", nil, "", []string{"INBOX: refused"}},
	}
	for name, r := range rows {
		dir, api := account(t, r.format, r.files, r.dump)
		var b strings.Builder
		n, err := scan([]string{dir}, api, &b)
		if err != nil || n != len(r.want) {
			t.Errorf("%s: %d faults, err %v, want %d:\n%s", name, n, err, len(r.want), b.String())
		}
		for _, w := range r.want {
			if !strings.Contains(b.String(), w) {
				t.Errorf("%s: no %q in\n%s", name, w, b.String())
			}
		}
	}
	if _, err := scan([]string{t.TempDir()}, nil, io.Discard); err == nil {
		t.Error("a directory without accounts passed")
	}
}

// A deleted folder whose file is still open stays in the trash of the store or
// of the index: counted, no fault, and none of its files is a message (#3152).
func TestTheScanCountsTheTrash(t *testing.T) {
	sdbox := `{"uid_validity":7,"next_uid":2,"records":[{"uid":1,"filename":"1","vsize":1}]}`
	kept := []string{"sdbox/mailboxes/INBOX/dbox-Mails/u.1", "index/mailboxes/INBOX/dbox-Mails/yarilo.index"}
	for want, trash := range map[int][]string{
		0: nil,
		1: {"index/yarilo-trash/0a/.nfs000a"},
		2: {"sdbox/yarilo-trash/0a/mailboxes/Old/dbox-Mails/u.1", "index/yarilo-trash/0b/index/mailboxes/Old/dbox-Mails/yarilo.index"},
	} {
		dir, api := account(t, "sdbox", append(slices.Clone(kept), trash...), sdbox)
		var b strings.Builder
		n, err := scan([]string{dir}, api, &b)
		if err != nil || n != 0 {
			t.Errorf("%d trashed: %d faults, err %v:\n%s", want, n, err, b.String())
		}
		if w := fmt.Sprintf("%d deleted folders in the trash", want); !strings.Contains(b.String(), w) {
			t.Errorf("no %q in\n%s", w, b.String())
		}
	}
}

// A folder deleted while its index was open elsewhere kept its record and its
// index directory on NFS, and no client-side check saw it (#3152).
func TestTheScanFindsWhatADeletedFolderLeft(t *testing.T) {
	dump := `{"uid_validity":7,"next_uid":1,"records":[]}`
	const inbox = "index/mailboxes/INBOX/dbox-Mails/yarilo.index"
	for _, tc := range []struct {
		name, format, record string
		files                []string
		want                 []string
	}{
		{"all gone", "mdbox", "+ 7 1 INBOX\n+ 8 2 Old box\n- Old box\n", []string{"mdbox/mailboxes/INBOX/dbox-Mails/x", inbox}, nil},
		{"made again and listed", "mdbox", "+ 7 1 INBOX\n- INBOX\n+ 9 3 INBOX\n", []string{"mdbox/mailboxes/INBOX/dbox-Mails/x", inbox}, nil},
		{"still recorded", "mdbox", "+ 7 1 INBOX\n+ 8 2 Old box\n", nil, []string{"folder Old box is in yarilo.folders"}},
		{"maildir still recorded", "Maildir", "+ 7 1 INBOX\n+ 8 2 Old\n", nil, []string{"folder Old is in yarilo.folders"}},
		{"index left", "sdbox", "+ 7 1 INBOX\n", []string{"sdbox/mailboxes/INBOX/dbox-Mails/x", inbox, "index/mailboxes/A/B/dbox-Mails/x"},
			[]string{"folder A/B has an index directory"}},
		{"index inside the store root", "sdbox", "", []string{"sdbox/index/mailboxes/Old/dbox-Mails/x"}, []string{"folder Old has an index directory"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, api := account(t, tc.format, tc.files, dump)
			if err := os.WriteFile(filepath.Join(dir, user, "yarilo.folders"), []byte(tc.record), 0o600); err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			n, err := scan([]string{dir}, api, &b)
			if err != nil || n != len(tc.want) {
				t.Errorf("%d faults, err %v, want %d:\n%s", n, err, len(tc.want), b.String())
			}
			for _, w := range tc.want {
				if !strings.Contains(b.String(), w) {
					t.Errorf("no %q in\n%s", w, b.String())
				}
			}
		})
	}
}

func TestTwoBackendsAreCompared(t *testing.T) {
	one := folder{User: user, Name: "INBOX", Valid: 1, Next: 3, Records: []record{{UID: 1, Flags: []string{"a", "b"}, VSize: 5, GUID: "g"}}}
	change := func(f func(*folder)) []folder {
		c := one
		c.Records = slices.Clone(one.Records)
		f(&c)
		return []folder{c}
	}
	for name, r := range map[string]struct {
		other []folder
		want  int
	}{
		"same, flags in another order": {change(func(f *folder) { f.Records[0].Flags = []string{"b", "a"} }), 0},
		"flags":                        {change(func(f *folder) { f.Records[0].Flags = nil }), 1},
		"keywords":                     {change(func(f *folder) { f.Records[0].Keywords = []string{"k"} }), 1},
		"uid":                          {change(func(f *folder) { f.Records[0].UID = 2 }), 1},
		"size":                         {change(func(f *folder) { f.Records[0].VSize = 6 }), 1},
		"guid":                         {change(func(f *folder) { f.Records[0].GUID = "h" }), 1},
		"next uid":                     {change(func(f *folder) { f.Next = 4 }), 1},
		"uidvalidity":                  {change(func(f *folder) { f.Valid = 2 }), 1},
		"record count":                 {change(func(f *folder) { f.Records = nil }), 1},
		"another folder":               {change(func(f *folder) { f.Name = "Sent" }), 2},
	} {
		if got := compare([]folder{one}, r.other); len(got) != r.want {
			t.Errorf("%s: %v, want %d", name, got, r.want)
		}
	}
}

// script is a server that answers each command with the next part.
type script struct {
	io.Reader
	io.Writer
}

func TestTheReadComparesEveryMessage(t *testing.T) {
	f := folder{User: user, Name: "INBOX", Records: []record{{UID: 1, VSize: 3}, {UID: 2, VSize: 2}}}
	const before = "* OK hi\r\na1 OK in\r\n* 2 EXISTS\r\na2 OK open\r\n"
	first, second := "* 1 FETCH (UID 1 RFC822.SIZE 3 BODY[] {3}\r\na)\n)\r\n", "* 2 FETCH (UID 2 RFC822.SIZE 2 BODY[] {2}\r\nxx)\r\n"
	for name, r := range map[string]struct{ answers, want string }{
		"whole":           {before + first + second + "a3 OK done\r\n", ""},
		"one not read":    {before + first + "a3 OK done\r\n", "uid 2: in the index, not read"},
		"short body":      {before + first + "* 2 FETCH (UID 2 RFC822.SIZE 2 BODY[] {1}\r\nx)\r\na3 OK done\r\n", "uid 2: 1 bytes read"},
		"other size":      {before + first + "* 2 FETCH (UID 2 RFC822.SIZE 4 BODY[] {4}\r\nxxxx)\r\na3 OK done\r\n", "the index says 2"},
		"no body":         {before + first + "* 2 FETCH (UID 2 RFC822.SIZE 2 BODY[] NIL)\r\na3 OK done\r\n", "uid 2: no body"},
		"unknown message": {before + first + second + "* 3 FETCH (UID 9 RFC822.SIZE 1 BODY[] {1}\r\nx)\r\na3 OK done\r\n", "uid 9: read, not in the index"},
		"fetch refused":   {before + first + second + "a3 NO [UNAVAILABLE] stale\r\n", "fetch: answered NO [UNAVAILABLE] stale"},
		"no login":        {"* OK hi\r\na1 NO bad\r\n", "login: answered NO bad"},
		"folder refused":  {"* OK hi\r\na1 OK in\r\na2 NO gone\r\n", "examine: answered NO gone"},
		"cut":             {before + "* 1 FETCH (UID 1 BODY[] {30}\r\nab", "fetch: literal of 30 bytes ended after 2"},
	} {
		got := strings.Join(readUser(script{strings.NewReader(r.answers), io.Discard}, user, "p", []folder{f}), "\n")
		if (r.want == "") != (got == "") || !strings.Contains(got, r.want) {
			t.Errorf("%s: %q, want %q", name, got, r.want)
		}
	}
	f.Name = "Größe"
	if got := readUser(script{strings.NewReader("* OK hi\r\na1 OK in\r\n"), io.Discard}, user, "p", []folder{f}); len(got) != 1 || !strings.Contains(got[0], "not read") {
		t.Errorf("a name the tool cannot send: %v", got)
	}
}

func TestTheCompareStepReadsScans(t *testing.T) {
	dir, api := account(t, "mdbox", nil, `{"next_uid":1}`)
	p := filepath.Join(t.TempDir(), "scan")
	out, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scan([]string{dir}, api, out); err != nil {
		t.Fatal(err)
	}
	_ = out.Close()
	var b strings.Builder
	if n, err := run([]string{"compare", p, p}, nil, &b); n != 0 || err != nil || b.String() != "compared 1 folders, 0 records, 0 faults\n" {
		t.Errorf("%d %v %q", n, err, b.String())
	}
	for _, args := range [][]string{nil, {"scan"}, {"compare", p}, {"compare", p, p + "x"}, {"read", "x", p + "x"}} {
		if _, err := run(args, strings.NewReader(""), io.Discard); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}
