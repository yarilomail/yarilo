package imap

import (
	"errors"
	"time"

	imaplib "github.com/emersion/go-imap/v2"

	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// FTSOptions wires full-text search into IMAP sessions. Nil Client disables
// FTS entirely - SEARCH keeps the sequential scan.
type FTSOptions struct {
	Client ftsproto.Client
	// Chain must match the yarilo-fts service's configured language SET
	// (order-independent) so query expansion covers exactly the languages
	// indexing could have picked. Query expansion is deliberately asymmetric
	// from indexing: it fans out through every configured language, OR'd
	// together, since a query doesn't know which single language a given
	// message was auto-detected as.
	Chain *language.MultiChain
	// AddMissing / ReadFallback / Timeout / Strict - see https://doc.yarilomail.org/latest/features/fts.html §11.
	AddMissing   string
	ReadFallback bool
	Timeout      time.Duration
	Strict       bool
	// FirstIndexGrace bounds the wait for a mailbox with nothing indexed yet.
	// See the cold-start comment in ftsCatchUp: the lag heuristic needs
	// movement to judge, and a first index provides none (#1379).
	FirstIndexGrace time.Duration
	// Autoindex triggers INDEX on delivered events; MaxRecent is the
	// autoindex throttle forwarded to the service.
	Autoindex bool
	MaxRecent int
	// SearchEnabled gates SEARCH only (fts_search): false degrades every SEARCH
	// to the sequential scan while indexing/autoindex/write-through keep
	// running. An incident-response knob for "the FTS engine is misbehaving,
	// stop querying it, but don't let the index go stale." Distinct from
	// fts.enabled (all-or-nothing, including indexing) at the config layer.
	SearchEnabled bool
	// PollInterval and StallTimeout: fts_search_poll_interval_ms and
	// fts_search_stall_timeout_ms.
	PollInterval, StallTimeout time.Duration
}

// searchOptions is the evaluator's share of the FTS wiring.
func (o FTSOptions) searchOptions() search.Options {
	return search.Options{
		Client: o.Client, Chain: o.Chain, AddMissing: o.AddMissing, ReadFallback: o.ReadFallback,
		Timeout: o.Timeout, Strict: o.Strict, FirstIndexGrace: o.FirstIndexGrace, Enabled: o.SearchEnabled,
		PollInterval: o.PollInterval, StallTimeout: o.StallTimeout, Protocol: "imap",
	}
}

// searchError answers a search the index could not serve: retry when the
// service waits on a dependency or is still indexing, NO otherwise (#1409).
func searchError(err error) *imaplib.Error {
	switch {
	case errors.Is(err, ftsproto.ErrUnavailable):
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Code: imaplib.ResponseCodeUnavailable,
			Text: "Full-text search is temporarily unavailable, try again"}
	case errors.Is(err, search.ErrStillIndexing):
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Mailbox is still being indexed, try again later"}
	}
	return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Full-text search unavailable"}
}

// relevancyScores normalizes raw per-UID engine weights to the RFC 4731/6203
// wire range, in order's enumeration order (one score per matched message,
// same order as the ESEARCH ALL data item). A per-result-set linear min-max
// scale to integers 1-100 - never 0, floored at 1 - with diff defaulting to
// 1.0 when every score is equal (avoids divide-by-zero; a uniform set maps to
// the floor value 1 for every message).
//
// order can include UIDs the engine returned no score for (matched only via a
// stripped, non-FTS criterion ANDed onto the search) - a plain map lookup
// would default those to 0.0 and corrupt the set's min-max range, dragging lo
// down to a fabricated zero and compressing everything else. Score-less UIDs
// are excluded from the lo/hi computation and floored to 1: "no ranking
// signal" is not "ranked lowest by the engine."
func relevancyScores(raw map[uint32]float64, order []uint32) []uint32 {
	if len(order) == 0 {
		return nil
	}
	var lo, hi float64
	haveRange := false
	for _, uid := range order {
		v, ok := raw[uid]
		if !ok {
			continue
		}
		if !haveRange || v < lo {
			lo = v
		}
		if !haveRange || v > hi {
			hi = v
		}
		haveRange = true
	}
	diff := hi - lo
	if diff == 0 {
		diff = 1.0
	}
	out := make([]uint32, len(order))
	for i, uid := range order {
		v, ok := raw[uid]
		if !ok || !haveRange {
			out[i] = 1
			continue
		}
		score := (v - lo) / diff * 100
		if score < 1 {
			out[i] = 1
		} else {
			out[i] = uint32(score)
		}
	}
	return out
}

// searchOptions is the session's: under user_key: password no index is built,
// so every text condition is answered by the sequential scan, which reads the
// mail with the key this session holds (owner, 2026-12-05; MAILCRYPT §14.4).
func (s *session) searchOptions() search.Options {
	o := s.srv.opts.FTS.searchOptions()
	if pm, ok := mailbox.Driver(s.box).(interface{ PasswordMode() bool }); ok && pm.PasswordMode() {
		o.Enabled = false
	}
	return o
}
