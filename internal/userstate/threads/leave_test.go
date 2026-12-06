package threads

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func guidN(cycle, i int) string { return fmt.Sprintf("%016x%016x", cycle+1, i+1) }

func fileSize(path string) int64 {
	var n int64
	for _, p := range []string{path, path + BaseSuffix} {
		if st, err := os.Stat(p); err == nil {
			n += st.Size()
		}
	}
	return n
}

func noHold(fn func() error) error { return fn() }

// An account whose mail is all expunged does not keep growing: a merge drops
// each G with the X that followed it, and the Message-IDs and subjects of the
// conversations left with no member (#2839).
func TestAMergeDropsWhatLeft(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	r := NewRecorder(nil)
	var sizes []int64
	for cycle := range 3 {
		var guids []string
		for i := range 50 {
			g := guidN(cycle, i)
			raw := fmt.Sprintf("Message-ID: <c%d-%d@x>\r\nIn-Reply-To: <c%d-0@x>\r\nSubject: cycle %d\r\n\r\n", cycle, i, cycle, cycle)
			if _, _, err := r.RecordNew("u", path, g, []byte(raw)); err != nil {
				t.Fatal(err)
			}
			guids = append(guids, g)
		}
		if n, err := r.Leave("u", path, guids); err != nil || n != len(guids) {
			t.Fatalf("leave: %d, %v", n, err)
		}
		if err := MergeStore(path, noHold); err != nil {
			t.Fatal(err)
		}
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range guids {
			if _, ok, _ := s.ThreadOfGUID(g); ok {
				t.Fatalf("cycle %d: %s is in a conversation after the merge", cycle, g)
			}
		}
		if _, ok, _ := s.ThreadOfMessage(fmt.Sprintf("<c%d-0@x>", cycle)); ok {
			t.Fatalf("cycle %d: the Message-ID of a conversation with no member is kept", cycle)
		}
		s.Close() //nolint:errcheck
		sizes = append(sizes, fileSize(path))
	}
	if sizes[2] > sizes[1] || sizes[1] > sizes[0] {
		t.Fatalf("the sidecar grew over cycles that expunged everything: %v bytes", sizes)
	}
}

// Thread/changes reports a conversation that lost a message as updated, and
// the one whose last message left as destroyed, from the log and from the
// pair (#2839).
func TestChangesReportALeave(t *testing.T) {
	for _, merged := range []bool{false, true} {
		t.Run(map[bool]string{false: "log", true: "pair"}[merged], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), FileName)
			r := NewRecorder(nil)
			a, b := guidN(0, 0), guidN(0, 1)
			thread, _, err := r.RecordNew("u", path, a, []byte("Message-ID: <a@x>\r\nSubject: s\r\n\r\n"))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := r.RecordNew("u", path, b, []byte("Message-ID: <b@x>\r\nIn-Reply-To: <a@x>\r\nSubject: Re: s\r\n\r\n")); err != nil {
				t.Fatal(err)
			}
			if merged {
				if err := MergeStore(path, noHold); err != nil {
					t.Fatal(err)
				}
			}
			head := func() int {
				st, err := Load(path)
				if err != nil {
					t.Fatal(err)
				}
				return st.Head()
			}
			since := head()
			if _, err := r.Leave("u", path, []string{b}); err != nil {
				t.Fatal(err)
			}
			ch, err := ChangesSince(path, since)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(ch.Updated) != "["+thread+"]" || len(ch.Destroyed) != 0 {
				t.Fatalf("one of two left: %+v, want %s updated", ch, thread)
			}
			since = ch.Head
			if _, err := r.Leave("u", path, []string{a}); err != nil {
				t.Fatal(err)
			}
			if ch, err = ChangesSince(path, since); err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(ch.Destroyed) != "["+thread+"]" || len(ch.Updated) != 0 {
				t.Fatalf("the last left: %+v, want %s destroyed", ch, thread)
			}
		})
	}
}
