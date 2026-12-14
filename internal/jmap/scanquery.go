package jmap

import (
	"log/slog"
	"strings"

	"github.com/emersion/go-message"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// scanEvaluator answers every condition, the text ones by reading each
// message: under user_key: password there is no full-text index, and the
// request holds the key that opens the mail (MAILCRYPT §14.4). Slower on a
// large folder than the index, and complete. A message it cannot read ends
// the query with that error rather than a partial answer.
type scanEvaluator struct {
	headerEvaluator
	err error
}

func (*scanEvaluator) unsupported(*jmapcore.EmailFilter) []string { return nil }

func (e *scanEvaluator) match(m *mailbox.MessageMeta, sf scopeFolder, scope *queryScope, f *jmapcore.EmailFilter) bool {
	if e.err != nil || !e.indexEvaluator.match(m, sf, scope, f) {
		return false
	}
	terms, present := scanConditions(f)
	if len(terms) == 0 && present == "" {
		return true
	}
	hdr, body, err := readMessageText(e.mbox, sf, m)
	if err != nil {
		slog.Debug("jmap: scan cannot read a message", "folder", sf.name, "uid", m.UID, "err", err)
		e.err = err
		return false
	}
	if present != "" && !hdr.Has(present) {
		return false
	}
	for _, t := range terms {
		if !t.matches(hdr, body) {
			return false
		}
	}
	return true
}

// scanConditions are the header conditions plus text and body, as the
// full-text confirmation reads them.
func scanConditions(f *jmapcore.EmailFilter) ([]verifyTerm, string) {
	terms, present := headerConditions(f)
	if f == nil {
		return terms, present
	}
	if v := deref(f.Text); v != "" {
		terms = append(terms, verifyTerm{headers: textHeaders, body: true, want: v})
	}
	if v := deref(f.Body); v != "" {
		terms = append(terms, verifyTerm{body: true, want: v})
	}
	return terms, present
}

// readMessageText is the header and every text part's decoded body joined.
func readMessageText(mbox mailbox.Box, sf scopeFolder, m *mailbox.MessageMeta) (message.Header, string, error) {
	rc, err := mbox.OpenMessage(sf.name, m)
	if err != nil {
		return message.Header{}, "", err
	}
	defer rc.Close() //nolint:errcheck
	entity, err := message.Read(rc)
	if err != nil && entity == nil {
		return message.Header{}, "", err
	}
	var text strings.Builder
	for _, p := range collectParts(entity, "", nil) {
		if strings.HasPrefix(p.mediaType, "text/") {
			text.WriteString(p.body)
			text.WriteString("\n")
		}
	}
	return entity.Header, text.String(), nil
}
