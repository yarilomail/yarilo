package locks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// peerKey carries the address a request came from down to the backend, which
// stores it with the lock it grants (#3092).
type peerKey struct{}

func withPeer(ctx context.Context, peer string) context.Context {
	return context.WithValue(ctx, peerKey{}, peer)
}

func peerFrom(ctx context.Context) string {
	p, _ := ctx.Value(peerKey{}).(string)
	return p
}

// BusyError is a queued wait that ran out, naming the holder when the server
// said who it was. It stands for context.DeadlineExceeded, which callers classify on.
type BusyError struct {
	Resource string
	Wait     time.Duration
	Holder   Holder
}

// Error says the wait ran out and who held the lock.
func (e *BusyError) Error() string {
	return fmt.Sprintf("wait ran out after %s: %s", e.Wait.Round(time.Millisecond), e.Holder)
}

// Is matches context.DeadlineExceeded only: ErrBusy after a queued wait would
// change how every caller of Acquire classifies the error.
func (e *BusyError) Is(target error) bool { return target == context.DeadlineExceeded }

// HeldError is ErrBusy from a try with no wait, naming the holder the
// server gave (#3109).
type HeldError struct {
	Resource string
	Holder   Holder
}

// Error is ErrBusy's text with the holder.
func (e *HeldError) Error() string { return ErrBusy.Error() + ": " + e.Holder.String() }

// Is makes errors.Is(err, ErrBusy) hold, as for a bare ErrBusy.
func (e *HeldError) Is(target error) bool { return target == ErrBusy }

// heldErr is err with the holder of lock when a busy answer named one.
func heldErr(err error, lock Lock) error {
	if !errors.Is(err, ErrBusy) || lock.Owner == "" {
		return err
	}
	return &HeldError{Resource: lock.Resource, Holder: lock.holder()}
}

// BusyHolder returns the holder a refused lock named, and whether it named one.
func BusyHolder(err error) (Holder, bool) {
	var be *BusyError
	if errors.As(err, &be) && be.Holder.Owner != "" {
		return be.Holder, true
	}
	var he *HeldError
	if errors.As(err, &he) && he.Holder.Owner != "" {
		return he.Holder, true
	}
	return Holder{}, false
}

// LogAttrs is the holder as log fields, the same four on every refusal line.
func (h Holder) LogAttrs() []any {
	return []any{"held_by", orUnknown(h.Owner), "held_site", orUnknown(h.Site), "held_from", orUnknown(h.Peer), "held_for", h.heldFor()}
}

// String is the holder for an error text, "holder unknown" when nobody was named.
func (h Holder) String() string {
	if h.Owner == "" {
		return "holder unknown"
	}
	return fmt.Sprintf("held by %s (site %s, from %s) for %s", h.Owner, orUnknown(h.Site), orUnknown(h.Peer), h.heldFor())
}

func (h Holder) heldFor() string {
	if !h.HeldKnown {
		return "unknown"
	}
	return h.Held.Round(time.Millisecond).String()
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// busyFields is the holder as the BUSY frame carries it after the verb:
// owner, site, peer, and the age of the hold in milliseconds, empty when unknown.
func busyFields(h Holder) []string {
	held := ""
	if h.HeldKnown {
		held = strconv.FormatInt(h.Held.Milliseconds(), 10)
	}
	return []string{respBusy, h.Owner, h.Site, h.Peer, held}
}

// parseBusy reads a BUSY frame. A server of the release before #3092 sends
// owner and site only, and the rest reads as unknown.
func parseBusy(resp []string) Holder {
	h := Holder{Site: SiteUnknown}
	if len(resp) > 1 {
		h.Owner = resp[1]
	}
	if len(resp) > 2 && resp[2] != "" {
		h.Site = resp[2]
	}
	if len(resp) > 3 {
		h.Peer = resp[3]
	}
	if len(resp) > 4 && resp[4] != "" {
		if ms, err := strconv.ParseInt(resp[4], 10, 64); err == nil && ms >= 0 {
			h.Held, h.HeldKnown = time.Duration(ms)*time.Millisecond, true
		}
	}
	return h
}

func (h Holder) busyLock(resource string) Lock {
	return Lock{Resource: resource, Owner: h.Owner, Site: h.Site, Peer: h.Peer, Held: h.Held, HeldKnown: h.HeldKnown}
}

func (l Lock) holder() Holder {
	return Holder{Owner: l.Owner, Site: l.Site, Peer: l.Peer, Held: l.Held, HeldKnown: l.HeldKnown}
}
