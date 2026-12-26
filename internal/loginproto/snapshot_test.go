package loginproto

import (
	"bufio"
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func fullSnapshot() *Snapshot {
	return &Snapshot{
		Seq: 7, Enabled: []string{"CONDSTORE", "QRESYNC"}, Selected: "INBOX/Sub folder", Examine: true,
		UIDValidity: 1798000000, ViewModSeq: 1<<40 + 3, ViewUIDNext: 4242, ViewCount: 4000,
		Flags: []string{`\Seen`, `\Answered`, "$Label1"}, PermanentFlags: []string{`\Seen`, `\*`},
		SearchRes: "1:5,9,100:200", Notify: "SET (SELECTED (MessageNew MessageExpunge))", Idle: true, IdleTag: "a17",
	}
}

// Every field comes back as written, and a session with nothing selected too.
func TestASnapshotDecodesToWhatWasEncoded(t *testing.T) {
	for _, s := range []*Snapshot{fullSnapshot(), {Seq: 1}} {
		got, err := DecodeSnapshot(s.Encode())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, s) {
			t.Errorf("got %+v, want %+v", got, s)
		}
	}
}

// A snapshot that is cut, padded, of another version, or whose lengths point
// past its end does not decode; none of them panics.
func TestABrokenSnapshotIsRefused(t *testing.T) {
	good := fullSnapshot().Encode()
	cases := map[string][]byte{
		"empty":           nil,
		"other version":   append([]byte{SnapshotVersion + 1}, good[1:]...),
		"trailing byte":   append(append([]byte(nil), good...), 0),
		"huge list count": {SnapshotVersion, 1, 0, 0xff, 0xff, 0xff, 0xff, 0x0f},
		"string too long": {SnapshotVersion, 1, 0, 1, 50, 'a'},
		"selected flag without folder": func() []byte {
			b := (&Snapshot{Seq: 1}).Encode()
			b[2] |= snapFlagSelected
			return b
		}(),
		// A 33-bit number where UIDValidity is: version, seq, flags, no
		// extensions, no folder, then the number.
		"uidvalidity over 32 bits": {SnapshotVersion, 1, 0, 0, 0, 0x80, 0x80, 0x80, 0x80, 0x10},
	}
	for cut := 1; cut < len(good); cut++ {
		if _, err := DecodeSnapshot(good[:cut]); err == nil {
			t.Errorf("cut at %d of %d decodes", cut, len(good))
		}
	}
	for name, b := range cases {
		if _, err := DecodeSnapshot(b); !errors.Is(err, ErrSnapshot) {
			t.Errorf("%s: %v, want ErrSnapshot", name, err)
		}
	}
}

// SNAP, RESUME and CONT survive the line; CONT without RESUME, and either
// without MUX, are refused; LogValue shows sizes, not the state.
func TestThePreambleCarriesTheResumeFields(t *testing.T) {
	snap := fullSnapshot().Encode()
	p := Preamble{Addr: "192.0.2.1", SessionID: "s1", User: "u@d", Token: "t", Mux: true, Snap: true, Resume: snap,
		Cont: &FetchCont{UID: 77, Skip: 1234, Command: []byte("a7 FETCH 1:* (BODY.PEEK[])\r\n")}}
	got, err := Parse(bufio.NewReader(strings.NewReader(p.Format())))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Snap || !bytes.Equal(got.Resume, snap) || !reflect.DeepEqual(got.Cont, p.Cont) {
		t.Fatalf("got snap %v resume %d cont %+v", got.Snap, len(got.Resume), got.Cont)
	}
	if lv := p.String(); strings.Contains(lv, "INBOX") || strings.Contains(lv, "FETCH") {
		t.Errorf("the log value shows the state: %s", lv)
	}
	for name, line := range map[string]string{
		"CONT without RESUME": "YARILO\tMUX=1\tCONT=1:0:YQ==",
		"SNAP without MUX":    "YARILO\tSNAP=1",
		"RESUME without MUX":  "YARILO\tRESUME=AQ==",
		"RESUME not base64":   "YARILO\tMUX=1\tRESUME=!!",
		"CONT uid 0":          "YARILO\tMUX=1\tRESUME=AQ==\tCONT=0:0:YQ==",
		"CONT skip negative":  "YARILO\tMUX=1\tRESUME=AQ==\tCONT=1:-1:YQ==",
		"CONT no command":     "YARILO\tMUX=1\tRESUME=AQ==\tCONT=1:0:",
		"CONT two parts":      "YARILO\tMUX=1\tRESUME=AQ==\tCONT=1:0",
	} {
		if _, err := ParseLine(line); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

// SkipData drops exactly n data bytes across writes; control frames and the
// data after them go through, and Write reports every byte taken.
func TestSkipDataDropsTheGivenBytes(t *testing.T) {
	var out bytes.Buffer
	m := &muxWriter{w: &out}
	m.skip(7)
	for _, w := range []string{"abc", "defgh", "ij"} {
		if n, err := m.data([]byte(w)); err != nil || n != len(w) {
			t.Fatalf("data(%q) = %d, %v", w, n, err)
		}
	}
	if err := m.control(ControlTagged + " a1"); err != nil {
		t.Fatal(err)
	}
	d := NewDemux(bufio.NewReader(&out))
	var data []byte
	var controls []string
	for {
		typ, n, msg, err := d.Next()
		if err != nil {
			break
		}
		if typ == FrameControl {
			controls = append(controls, msg)
			continue
		}
		p, err := d.Data(make([]byte, n))
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, p...)
	}
	if string(data) != "hij" || len(controls) != 1 || controls[0] != "TAGGED a1" {
		t.Fatalf("data %q controls %q, want %q and one TAGGED", data, controls, "hij")
	}
}
