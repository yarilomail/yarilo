package sieve

import (
	"bytes"
	"context"
	"testing"

	"github.com/foxcpp/go-sieve/interp"
)

// handleStore remembers marks by handle and sender, as the real stores do.
type handleStore struct {
	ScriptStore
	marks map[string]bool
}

func (h *handleStore) VacationSent(_ context.Context, _, _, handle, sender string) (bool, error) {
	return h.marks[vacationID(handle, sender)], nil
}

func (h *handleStore) MarkVacationSent(_ context.Context, _, _, handle, sender string, _ int) error {
	h.marks[vacationID(handle, sender)] = true
	return nil
}

// Without :handle a vacation is its own arguments (RFC 5230 §4.7): a reply
// whose reason, :subject, :from or :mime changed answers the same sender
// again within :days; the same reply does not. An explicit :handle decides
// alone.
func TestAChangedVacationAnswersTheSameSenderAgain(t *testing.T) {
	const user, sender = "u@example.com", "bob@ext.test"
	raw := "From: bob@ext.test\r\nTo: u@example.com\r\nSubject: Hello\r\n\r\nbody\r\n"
	away := interp.VacationResponse{Body: "Away.", Subject: "Out", SubjectGiven: true}
	for _, tc := range []struct {
		name          string
		first, second interp.VacationResponse
		again         bool
	}{
		{"the same reply", away, away, false},
		{"another reason", away, interp.VacationResponse{Body: "Back Monday.", Subject: "Out", SubjectGiven: true}, true},
		{"another subject", away, interp.VacationResponse{Body: "Away.", Subject: "Out of office", SubjectGiven: true}, true},
		{"a subject now given", interp.VacationResponse{Body: "Away."}, interp.VacationResponse{Body: "Away.", Subject: "Out", SubjectGiven: true}, true},
		{"another :from", away, interp.VacationResponse{Body: "Away.", Subject: "Out", SubjectGiven: true, From: "u2@example.com"}, true},
		{"now :mime", away, interp.VacationResponse{Body: "Away.", Subject: "Out", SubjectGiven: true, IsMime: true}, true},
		{"one :handle, the text changed", interp.VacationResponse{Body: "Away.", Handle: "h"}, interp.VacationResponse{Body: "Back Monday.", Handle: "h"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := 0
			s := &Sender{cfg: vacationConfig(), send: func(context.Context, string, []string, *bytes.Reader) error {
				sent++
				return nil
			}}
			store := &handleStore{marks: map[string]bool{}}
			opts := FilterOptions{Username: user, EnvFrom: sender, EnvTo: user, MsgRaw: []byte(raw)}
			for _, r := range []interp.VacationResponse{tc.first, tc.second} {
				if err := s.sendVacation(context.Background(), store, opts, parseHeaders([]byte(raw)), r); err != nil {
					t.Fatal(err)
				}
			}
			want := 1
			if tc.again {
				want = 2
			}
			if sent != want {
				t.Errorf("%d replies sent, want %d", sent, want)
			}
		})
	}
}

// The default handle is short whatever the reason's length: the stores key
// on it.
func TestTheDefaultVacationHandleIsBounded(t *testing.T) {
	long := interp.VacationResponse{Body: string(bytes.Repeat([]byte("x"), 1<<16))}
	if h := vacationHandle(long); len(h) > 64 {
		t.Errorf("default handle is %d bytes", len(h))
	}
	if h := vacationHandle(interp.VacationResponse{Handle: "mine"}); h != "mine" {
		t.Errorf("explicit handle became %q", h)
	}
}
