package sieve

import "context"

// filterSend is a delivery's use of the engine as tests need it: the script
// runs, then its redirects and pipes go out, the keep comes back for one that
// did not when nothing else stores the message, and the notices follow.
func (e *Engine) filterSend(ctx context.Context, opts FilterOptions) (*FilterResult, error) {
	r, err := e.Filter(ctx, opts)
	if err != nil || r == nil || r.Reject != nil {
		return r, err
	}
	if t := e.SendTaken(ctx, opts, r); t.KeepBack && len(r.Deliveries) == 0 {
		r.Deliveries = append(r.Deliveries, Delivery{Folder: "INBOX", Implicit: true, FromKeep: true})
	}
	e.SendNotices(ctx, opts, r)
	return r, nil
}
