package loginproto

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

// countWriter keeps each write apart.
type countWriter struct{ writes [][]byte }

func (c *countWriter) Write(p []byte) (int, error) {
	c.writes = append(c.writes, append([]byte(nil), p...))
	return len(p), nil
}

// dataControl puts the last data frame and the control frame in one write,
// and the login pod reads the data, then the frame (#3078).
func TestDataControlEndsWithOneWrite(t *testing.T) {
	big := strings.Repeat("x", MaxFramePayload+5)
	for _, tc := range []struct {
		name, data, want string
		skip             int64
		discard          bool
		writes           int
	}{
		{"a line", "OK\r\n", "OK\r\n", 0, false, 1},
		{"no data", "", "", 0, false, 1},
		{"over one frame", big, big, 0, false, 2},
		{"skipped in part", "abcOK\r\n", "OK\r\n", 3, false, 1},
		{"discarded", "OK\r\n", "", 0, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &countWriter{}
			m := &muxWriter{w: w}
			m.skip(tc.skip)
			m.discard(tc.discard)
			if err := m.dataControl([]byte(tc.data), ControlDone); err != nil {
				t.Fatal(err)
			}
			if len(w.writes) != tc.writes {
				t.Fatalf("%d writes, want %d", len(w.writes), tc.writes)
			}
			d := NewDemux(bufio.NewReader(bytes.NewReader(bytes.Join(w.writes, nil))))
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
			if string(data) != tc.want || len(controls) != 1 || controls[0] != ControlDone {
				t.Fatalf("data %d bytes, controls %q; want %d bytes and one DONE", len(data), controls, len(tc.want))
			}
			first := FrameData
			if tc.want == "" {
				first = FrameControl
			}
			if last := w.writes[len(w.writes)-1]; last[0] != first {
				t.Fatalf("the last write starts with frame type %d, want %d", last[0], first)
			}
		})
	}
}
