package jmap

import (
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// Hits that tie on every comparator come back in id order, whatever order
// they were gathered in: a client paging with position sees each once (#3124).
func TestATieOnEveryComparatorIsBrokenByTheID(t *testing.T) {
	at := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	asc, desc := true, false
	for _, tc := range []struct {
		name string
		cmps []jmapcore.Comparator
	}{
		{"the default sort", nil},
		{"size ascending", []jmapcore.Comparator{{Property: "size", IsAscending: &asc}}},
		{"size then receivedAt descending", []jmapcore.Comparator{
			{Property: "size", IsAscending: &asc}, {Property: "receivedAt", IsAscending: &desc}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Gathered in reverse id order: a stable sort without the
			// tie-break keeps that order.
			hits := []queryHit{
				{id: "Md", received: at, size: 10},
				{id: "Mc", received: at, size: 10},
				{id: "Mb", received: at, size: 10},
				{id: "Ma", received: at, size: 10},
			}
			sortEmailHits(hits, tc.cmps)
			ids := make([]string, len(hits))
			for i, h := range hits {
				ids[i] = h.id
			}
			if got := strings.Join(ids, ","); got != "Ma,Mb,Mc,Md" {
				t.Errorf("order %s, want Ma,Mb,Mc,Md", got)
			}
		})
	}
}
