package sieve

import (
	"bytes"
	"context"
	"log/slog"
)

// Taken is what the actions that take the message elsewhere did at dispatch.
type Taken struct {
	// Sent: at least one redirect or pipe went out.
	Sent bool
	// KeepBack: a redirect or pipe without :copy did not go out and the
	// script did not discard, so the message goes to the default folder when
	// the script stored it nowhere.
	KeepBack bool
}

// The actions a script asks for that reach outside the mailbox are run by the
// caller once the delivery is accepted, never by Filter: a refused or failed
// delivery sends nothing. SendTaken runs the redirects and pipes; SendNotices
// the vacation replies, notifications and reports, last.

// SendTaken sends the result's redirects and runs its pipes. opts are the
// options Filter ran with.
func (e *Engine) SendTaken(ctx context.Context, opts FilterOptions, r *FilterResult) Taken {
	var t Taken
	if r == nil {
		return t
	}
	hdr := parseHeaders(opts.MsgRaw)
	if r.Message != nil {
		opts.MsgRaw = r.Message
	}
	if e.sender != nil {
		// A redirect skipped as a duplicate or a loop, or over the send limit,
		// is not sent.
		for _, rd := range r.Redirects {
			if e.redirectOne(ctx, opts, hdr, rd.Address) {
				t.Sent = true
			} else if !rd.Copy {
				t.KeepBack = true
			}
		}
	}
	for _, p := range r.Pipes {
		if r.pipeExec == nil {
			break
		}
		if err := r.pipeExec.Pipe(ctx, p.ProgramName, p.Args, bytes.NewReader(opts.MsgRaw)); err != nil {
			if p.Try {
				slog.Info("sieve: pipe failed (try)", "user", opts.Username, "program", p.ProgramName, "err", err)
			} else {
				slog.Error("sieve: pipe failed", "user", opts.Username, "program", p.ProgramName, "err", err)
			}
			if !p.Copy {
				t.KeepBack = true
			}
			continue
		}
		t.Sent = true
	}
	t.KeepBack = t.KeepBack && !r.discarded
	return t
}

// SendNotices sends the result's vacation replies, notifications and reports.
func (e *Engine) SendNotices(ctx context.Context, opts FilterOptions, r *FilterResult) {
	if r == nil || e.sender == nil {
		return
	}
	hdr := parseHeaders(opts.MsgRaw)
	if r.Message != nil {
		opts.MsgRaw = r.Message
	}
	for _, resp := range r.VacationReplies {
		if err := e.sender.sendVacation(ctx, e.store, opts, hdr, resp); err != nil {
			slog.Error("sieve: vacation failed", "user", opts.Username, "err", err)
		}
	}
	for _, n := range r.Notifications {
		if err := e.sender.sendNotify(ctx, opts, hdr, n); err != nil {
			slog.Error("sieve: notify failed", "user", opts.Username, "method", n.Method, "err", err)
		}
	}
	for _, rep := range r.Reports {
		if !e.sendLimit.allow(ctx, opts.Username, opts.HomeDir, "report") {
			continue
		}
		if err := e.sender.sendReport(ctx, opts, rep); err != nil {
			slog.Error("sieve: report failed", "user", opts.Username, "to", rep.Target, "err", err)
		}
	}
}
