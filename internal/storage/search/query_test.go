package search

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mboxenc"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

var queryNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

// queryFolder is five messages that differ in every key the table reads.
func queryFolder() (*mailbox.Folder, []*mailbox.MessageMeta, map[uint32]string) {
	f := &mailbox.Folder{Name: "Archive/2024", GUID: [16]byte{0xab, 1}, UIDValidity: 9}
	day := func(d int) time.Time { return time.Date(2024, 6, d, 10, 0, 0, 0, time.UTC) }
	text := map[uint32]string{
		1: "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: quarterly report\r\nDate: Mon, 3 Jun 2024 09:00:00 +0000\r\nX-Tag: blue\r\n\r\nnumbers inside\r\n",
		2: "From: carol@example.com\r\nTo: bob@example.com\r\nCc: dave@example.com\r\nSubject: lunch\r\nDate: Wed, 5 Jun 2024 09:00:00 +0000\r\n\r\npizza today\r\n",
		3: "From: alice@example.com\r\nTo: erin@example.com\r\nSubject: report draft\r\nDate: Fri, 7 Jun 2024 09:00:00 +0000\r\nX-Tag: red\r\n\r\n" + strings.Repeat("long ", 400) + "\r\n",
		4: "From: frank@example.com\r\nTo: bob@example.com\r\nSubject: invoice\r\nDate: Sun, 9 Jun 2024 09:00:00 +0000\r\n\r\npay now\r\n",
		5: "From: alice@example.com\r\nBcc: grace@example.com\r\nSubject: weekend\r\n\r\nno date header\r\n",
	}
	metas := []*mailbox.MessageMeta{
		{UID: 1, Flags: []string{`\Seen`}, InternalDate: day(3), ModSeq: 10, GUID: [16]byte{1}},
		{UID: 2, Flags: []string{`\Seen`, `\Flagged`}, Keywords: []string{"$Work"}, InternalDate: day(5), ModSeq: 20, GUID: [16]byte{2}},
		{UID: 4, Flags: []string{`\Answered`}, InternalDate: day(7), ModSeq: 30, GUID: [16]byte{4}, SaveDate: uint32(day(8).Unix()),
			VirtualBacking: 3, VirtualRealUID: 40},
		{UID: 7, Flags: []string{`\Deleted`, `\Draft`}, InternalDate: day(9), ModSeq: 40, GUID: [16]byte{7}},
		{UID: 9, InternalDate: day(11), ModSeq: 50, GUID: [16]byte{9}},
	}
	byUID := map[uint32]string{}
	for i, m := range metas {
		byUID[m.UID] = text[uint32(i+1)]
		m.Size = uint32(len(byUID[m.UID]))
	}
	return f, metas, byUID
}

// fileTime stands for the change time of a file whose record keeps no save
// date: two days after it was received.
func fileTime(m *mailbox.MessageMeta) time.Time { return m.InternalDate.Add(48 * time.Hour) }

// savedOf is the save date as a store answers it: the record's, else the
// file's change time.
func savedOf(m *mailbox.MessageMeta) func() (time.Time, error) {
	return func() (time.Time, error) {
		if m.SaveDate != 0 {
			return time.Unix(int64(m.SaveDate), 0).UTC(), nil
		}
		return fileTime(m), nil
	}
}

// evalQuery is the uids the query keeps in the folder.
func evalQuery(t *testing.T, o Options, q *Query, f *mailbox.Folder, msgs []*mailbox.MessageMeta, text map[uint32]string) []uint32 {
	t.Helper()
	fm := o.Matcher(q, "u@example.com", f, msgs, '/')
	var out []uint32
	for i, m := range msgs {
		ok, err := fm.Match(Message{Seq: uint32(i + 1), Meta: m, Raw: func() ([]byte, error) { return []byte(text[m.UID]), nil }, Saved: savedOf(m)})
		if err != nil {
			t.Fatalf("uid %d: %v", m.UID, err)
		}
		if ok {
			out = append(out, m.UID)
		} else if q.OldestOnly {
			break
		}
	}
	return out
}

func mustQuery(t *testing.T, text string) *Query {
	t.Helper()
	q, err := ParseQuery(text, queryNow)
	if err != nil {
		t.Fatalf("ParseQuery(%q): %v", text, err)
	}
	return q
}

// Every IMAP key reads here as IMAP SEARCH reads it: the same text through
// the query and through the IMAP parser keeps the same messages.
func TestEveryIMAPKeyReadsAsIMAPSearch(t *testing.T) {
	f, msgs, text := queryFolder()
	for _, imap := range []string{
		"ALL", "SEEN", "UNSEEN", "FLAGGED", "UNFLAGGED", "ANSWERED", "UNANSWERED", "DELETED", "UNDELETED",
		"DRAFT", "UNDRAFT", "NEW", "OLD", "RECENT", "KEYWORD $Work", "UNKEYWORD $Work",
		"UID 2:7", "UID 9", "2:3", "1,5",
		`FROM alice`, `TO bob`, `CC dave`, `BCC grace`, `SUBJECT report`, `BODY pizza`, `TEXT numbers`,
		`HEADER X-Tag blue`, `HEADER X-Tag ""`,
		"BEFORE 7-Jun-2024", "ON 5-Jun-2024", "SINCE 7-Jun-2024",
		"SENTBEFORE 5-Jun-2024", "SENTON 7-Jun-2024", "SENTSINCE 7-Jun-2024",
		"LARGER 200", "SMALLER 200", "MODSEQ 30",
		"NOT SEEN", "OR SEEN DRAFT", "OR (FROM alice SEEN) KEYWORD $Work", "NOT (SEEN FLAGGED)",
		"SEEN FROM alice", "(OR ANSWERED DELETED) UNSEEN",
	} {
		t.Run(imap, func(t *testing.T) {
			crit, err := imapserver.ParseSearchCriteria(imap)
			if err != nil {
				t.Fatalf("the IMAP parser refuses %q: %v", imap, err)
			}
			var want []uint32
			for i, m := range msgs {
				if Match(uint32(i+1), m, crit, []byte(text[m.UID])) && (crit.ModSeq == nil || m.ModSeq >= crit.ModSeq.ModSeq) {
					want = append(want, m.UID)
				}
			}
			got := evalQuery(t, Options{}, mustQuery(t, imap), f, msgs, text)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("%q keeps %v, IMAP SEARCH keeps %v", imap, got, want)
			}
		})
	}
}

// The reference's own keys, and dates and sizes in each form.
func TestTheQueryKeysOfItsOwn(t *testing.T) {
	f, msgs, text := queryFolder()
	for _, tc := range []struct {
		q    string
		want string
	}{
		{"MAILBOX Archive/2024", "[1 2 4 7 9]"},
		{"MAILBOX Archive/*", "[1 2 4 7 9]"},
		{"MAILBOX Archive/%", "[1 2 4 7 9]"},
		{"MAILBOX %", "[]"},
		{"MAILBOX INBOX", "[]"},
		{"MAILBOX-GUID ab010000000000000000000000000000", "[1 2 4 7 9]"},
		{"MAILBOX-GUID AB010000000000000000000000000000", "[1 2 4 7 9]"},
		{"MAILBOX-GUID 00000000000000000000000000000000", "[]"},
		{"GUID 04000000000000000000000000000000", "[4]"},
		{"BEFORE 2024-06-07", "[1 2]"},
		{"SINCE 2024-06-07", "[4 7 9]"},
		{"ON 2024-06-07", "[4]"},
		{fmt.Sprintf("SINCE %d", time.Date(2024, 6, 9, 10, 0, 0, 0, time.UTC).Unix()), "[7 9]"},
		{"SINCE 30d", "[]"},
		{"BEFORE 30d", "[1 2 4 7 9]"},
		{`SINCE "2 weeks"`, "[]"},
		{"SENTBEFORE 2024-06-05", "[1]"},
		{"SENTSINCE 2024-06-09", "[7]"},
		{"LARGER 1k", "[4]"},
		{"SMALLER 1K", "[1 2 7 9]"},
		{"LARGER 1kB", "[4]"},
		{"SMALLER 2M", "[1 2 4 7 9]"},
		// The save date is the record's (uid 4), else the file's change time,
		// two days after receipt here: every message has one.
		{"SAVEDATESUPPORTED", "[1 2 4 7 9]"},
		{"NOT SAVEDATESUPPORTED", "[]"},
		{"SAVEDON 2024-06-08", "[4]"},
		{"X-SAVEDON 2024-06-08", "[4]"},
		{"SAVEDBEFORE 2024-06-06", "[1]"},
		{"X-SAVEDBEFORE 2024-06-06", "[1]"},
		{"SAVEDSINCE 2024-06-08", "[4 7 9]"},
		{"X-SAVEDSINCE 2024-06-08", "[4 7 9]"},
		{"SAVEDON 8-Jun-2024", "[4]"},
		{"SAVEDON 5-Jun-2024", "[1]"},
		// OLDER and YOUNGER: seconds back from now against the received date.
		{fmt.Sprintf("OLDER %d", int(queryNow.Sub(time.Date(2024, 6, 6, 0, 0, 0, 0, time.UTC)).Seconds())), "[1 2]"},
		{fmt.Sprintf("YOUNGER %d", int(queryNow.Sub(time.Date(2024, 6, 6, 0, 0, 0, 0, time.UTC)).Seconds())), "[4 7 9]"},
		{fmt.Sprintf("OLDER %d", int(queryNow.Sub(time.Date(2024, 6, 7, 10, 0, 0, 0, time.UTC)).Seconds())), "[1 2 4]"},
		{fmt.Sprintf("YOUNGER %d", int(queryNow.Sub(time.Date(2024, 6, 7, 10, 0, 0, 0, time.UTC)).Seconds())), "[4 7 9]"},
		{"YOUNGER 86400", "[]"},
		{"X-GUID 04000000000000000000000000000000", "[4]"},
		{"X-MAILBOX Archive/*", "[1 2 4 7 9]"},
		{"X-MAILBOX INBOX", "[]"},
		// X-REAL-UID: the uid a virtual record stands for, else its own.
		{"X-REAL-UID 40", "[4]"},
		{"X-REAL-UID 4", "[]"},
		{"X-REAL-UID 1:2", "[1 2]"},
		{"OLDESTONLY BEFORE 2024-06-06", "[1 2]"},
		{"OLDESTONLY SEEN", "[1 2]"},
		{"OLDESTONLY UNSEEN", "[]"},
		// An OR anywhere in a list makes it an OR of its keys, as the reference
		// reads it; a parenthesis keeps it to the group.
		{"SEEN OR DRAFT", "[1 2 7]"},
		{"MAILBOX INBOX OR SEEN", "[1 2]"},
		{"MAILBOX Archive/2024 (SEEN OR DRAFT)", "[1 2 7]"},
		{"NOT MAILBOX INBOX SEEN", "[1 2]"},
		{"mailbox Archive/2024 seen", "[1 2]"},
	} {
		t.Run(tc.q, func(t *testing.T) {
			if got := fmt.Sprint(evalQuery(t, Options{}, mustQuery(t, tc.q), f, msgs, text)); got != tc.want {
				t.Fatalf("%q keeps %s, want %s", tc.q, got, tc.want)
			}
		})
	}
}

// A query that does not read is refused naming what it stopped at.
func TestAQueryThatDoesNotReadIsRefused(t *testing.T) {
	for _, tc := range []struct{ q, says string }{
		{"", "empty"},
		{"FOO", `"FOO"`},
		{"SINCE yesterday", "not a date"},
		{"LARGER lots", "not a size"},
		{"MAILBOX", "needs a value"},
		{"(SEEN", "not closed"},
		{"SEEN)", "closes nothing"},
		{"()", "holds no key"},
		{"SEEN OR", "OR needs a key"},
		{"NOT", "NOT needs a key"},
		{`SUBJECT "open`, "not closed"},
		{`"SEEN"`, "where a key is expected"},
		{"$", "saved search result"},
		{"UID abc", "UID abc"},
		{"MAILBOX \xff", "UTF-8"},
		{"OLDER 0", "positive number of seconds"},
		{"YOUNGER soon", "positive number of seconds"},
		{"X-REAL-UID x", "not a UID set"},
		{"X-MAILBOX &Jjo", "modified UTF-7"},
		{"FUZZY SUBJECT x", "SEARCH=FUZZY"},
		{"MIMEPART (TYPE text)", "MIME part"},
		{"INTHREAD REFS SUBJECT x", "INTHREAD"},
	} {
		_, err := ParseQuery(tc.q, queryNow)
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("ParseQuery(%q) = %v, want an error saying %q", tc.q, err, tc.says)
		}
	}
}

// The folder keys choose folders before one is opened; MAILBOX-GUID can say
// no only once the folder's GUID is known.
func TestTheFolderKeysChooseFoldersFirst(t *testing.T) {
	guid := [16]byte{0xab, 1}
	for _, tc := range []struct {
		q           string
		name        string
		unopened    bool
		withTheGUID bool
	}{
		{"MAILBOX INBOX SEEN", "INBOX", true, true},
		{"MAILBOX INBOX SEEN", "Archive", false, false},
		{"MAILBOX Arch* SEEN", "Archive/2024", true, true},
		{"MAILBOX Archive/% SEEN", "Archive/2024/q1", false, false},
		{"MAILBOX INBOX OR SEEN", "Archive", true, true},
		{"NOT MAILBOX INBOX", "INBOX", false, false},
		{"MAILBOX-GUID ab010000000000000000000000000000", "Sent", true, true},
		{"MAILBOX-GUID 00000000000000000000000000000000", "Sent", true, false},
		{"SEEN", "Sent", true, true},
		{"X-MAILBOX " + mboxenc.ToModUTF7("Архів") + " SEEN", "Архів", true, true},
		{"X-MAILBOX " + mboxenc.ToModUTF7("Архів") + " SEEN", "Archive", false, false},
	} {
		q := mustQuery(t, tc.q)
		if got := q.MayMatchIn(tc.name, nil, '/'); got != tc.unopened {
			t.Errorf("%q over %s before opening = %v, want %v", tc.q, tc.name, got, tc.unopened)
		}
		if got := q.MayMatchIn(tc.name, &guid, '/'); got != tc.withTheGUID {
			t.Errorf("%q over %s with its GUID = %v, want %v", tc.q, tc.name, got, tc.withTheGUID)
		}
	}
}

// A text key asks the index on an indexed folder and scans an unindexed one,
// and both keep the same messages.
func TestATextKeyUsesTheIndexWhereItAnswers(t *testing.T) {
	f, msgs, b := folderOf(t)
	text := b.text
	q := mustQuery(t, "MAILBOX INBOX SUBJECT needle")
	scanned := evalQuery(t, Options{}, q, f, msgs, text)
	idx := &fakeIndex{definite: []uint32{1, 3}, indexed: 3}
	indexed := evalQuery(t, Options{Client: idx, Chain: chain(t), Enabled: true}, q, f, msgs, text)
	if fmt.Sprint(scanned) != "[1 3]" || fmt.Sprint(indexed) != fmt.Sprint(scanned) {
		t.Fatalf("scan keeps %v, the index %v; want [1 3] from both", scanned, indexed)
	}
	// The index's answer is taken: a uid it does not name is not read.
	reads := 0
	fm := Options{Client: idx, Chain: chain(t), Enabled: true}.Matcher(q, "u", f, msgs, '/')
	for i, m := range msgs {
		if _, err := fm.Match(Message{Seq: uint32(i + 1), Meta: m, Saved: savedOf(m), Raw: func() ([]byte, error) {
			reads++
			return []byte(text[m.UID]), nil
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if reads != 0 {
		t.Errorf("the matcher read %d messages the index had answered for", reads)
	}
}

// A message the matcher must read and cannot is an error, not a non-match.
func TestAnUnreadableMessageIsAnError(t *testing.T) {
	f, msgs, _ := queryFolder()
	fm := Options{}.Matcher(mustQuery(t, "BODY pizza"), "u", f, msgs, '/')
	_, err := fm.Match(Message{Seq: 1, Meta: msgs[0], Raw: func() ([]byte, error) { return nil, io.ErrUnexpectedEOF }})
	if err == nil {
		t.Fatal("an unreadable message matched or did not, with no error")
	}
	// A save date that cannot be read is an error too, for both keys.
	for _, q := range []string{"SAVEDBEFORE 30d", "SAVEDATESUPPORTED"} {
		fm = Options{}.Matcher(mustQuery(t, q), "u", f, msgs, '/')
		if _, err := fm.Match(Message{Seq: 1, Meta: msgs[0], Saved: func() (time.Time, error) { return time.Time{}, io.ErrUnexpectedEOF }}); err == nil {
			t.Errorf("%s over a file that cannot be read: no error", q)
		}
	}
	// A key that needs no bytes does not read them.
	fm = Options{}.Matcher(mustQuery(t, "SEEN SENTBEFORE 3-Jun-2030"), "u", f, msgs, '/')
	if ok, err := fm.Match(Message{Seq: 4, Meta: msgs[3], Raw: func() ([]byte, error) { return nil, io.ErrUnexpectedEOF }}); err != nil || ok {
		t.Fatalf("an unseen message under SEEN: %v %v, want no read and no match", ok, err)
	}
}
