package sieve

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gosieve "github.com/foxcpp/go-sieve"
	"github.com/foxcpp/go-sieve/interp"

	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// Engine executes Sieve scripts during LMTP delivery.
type Engine struct {
	cfg          config.SieveConfig
	store        ScriptStore
	sender       *Sender
	dupTrackers  sync.Map
	dupDict      dict.Dict    // when non-nil, duplicate dedup is dict-backed (cross-pod with redis)
	sendLimit    *sendLimit   // sieve_send_rate_limit; counts nothing at 0
	memForwards  sync.Map     // memory driver: per-user redirect records
	locker       locks.Locker // coordinates the file-backed duplicate dedup
	globalBefore []*gosieve.Script
	globalAfter  []*gosieve.Script

	// imapsieve (RFC 6785) global admin scripts, run before/after the
	// mailbox-bound script on each IMAP event.
	imapGlobalBefore []*gosieve.Script
	imapGlobalAfter  []*gosieve.Script
}

// New creates a Sieve Engine. locker is used for cross-process write coordination.
// d is the dict instance for the redis scripts driver; ignored when driver is "fs".
// dupDict backs the duplicate test (RFC 7352); nil falls back to per-process
// in-memory dedup.
func New(cfg config.SieveConfig, locker locks.Locker, d dict.Dict, dupDict dict.Dict) *Engine {
	var s *Sender
	if cfg.SubmissionHost != "" {
		s = newSender(cfg)
	}
	e := &Engine{
		cfg:     cfg,
		store:   NewScriptStore(cfg.ScriptsDriver, cfg.DefaultName, locker, d),
		sender:  s,
		dupDict: dupDict,
		locker:  locker,
	}
	e.sendLimit = newSendLimit(cfg.SendRateLimit, cfg.DuplicateDriver, dupDict, locker)
	if s != nil {
		s.limit = e.sendLimit
	}
	admin := AdminExtensions(cfg)
	e.globalBefore = loadGlobalScripts(cfg.GlobalBefore, admin, cfg.MaxRedirects)
	e.globalAfter = loadGlobalScripts(cfg.GlobalAfter, admin, cfg.MaxRedirects)
	if cfg.ImapSieveEnabled {
		e.imapGlobalBefore = loadGlobalScripts(cfg.ImapSieveGlobalBefore, admin, cfg.MaxRedirects)
		e.imapGlobalAfter = loadGlobalScripts(cfg.ImapSieveGlobalAfter, admin, cfg.MaxRedirects)
	}
	return e
}

// loadGlobalScripts compiles the administrator's before/after scripts, held to
// the administrator's set; one that uses more is logged and left out (#2290).
func loadGlobalScripts(paths []string, admin ExtensionSet, maxRedirects int) []*gosieve.Script {
	if len(paths) == 0 {
		return nil
	}
	opts := CompileOptions(admin)
	var scripts []*gosieve.Script
	for _, p := range paths {
		src, err := os.ReadFile(p)
		if err != nil {
			slog.Error("sieve: global script read error", "path", p, "err", err)
			continue
		}
		script, err := gosieve.Load(bytes.NewReader(src), opts)
		if err != nil {
			slog.Error("sieve: global script compile error", "path", p, "err", err)
			continue
		}
		if err := CheckExtensions(script, admin); err != nil {
			slog.Error("sieve: global script uses a forbidden extension, skipping", "path", p, "err", err)
			continue
		}
		if err := CheckRedirects(src, maxRedirects); err != nil {
			slog.Error("sieve: global script refused, skipping", "path", p, "err", err)
			continue
		}
		scripts = append(scripts, script)
	}
	return scripts
}

// InitUser seeds the active-script pointer with the default keep script on first delivery.
func (e *Engine) InitUser(ctx context.Context, username, homeDir string) error {
	return e.store.InitUser(ctx, username, homeDir)
}

// FilterOptions holds the per-message context passed to Filter.
type FilterOptions struct {
	Username string
	HomeDir  string
	EnvFrom  string
	EnvTo    string
	// OrigRcpt is the recipient as first given (LMTP ORCPT), when known.
	OrigRcpt string
	// IdentityAliases are the userdb identity_aliases: the addresses besides
	// the login the user may send as, the set JMAP offers. A script's :from
	// must be one of them or the login (ownFrom).
	IdentityAliases []string
	AuthUser        string
	MsgRaw          []byte
	// FolderExists is called by the mailboxexists Sieve test (RFC 5490).
	FolderExists func(ctx context.Context, folder string) (bool, error)
	// MailboxByID resolves a MAILBOXID (RFC 8474 objectid) to the folder name
	// carrying it. Called by fileinto :mailboxid and mailboxidexists (RFC 9042).
	// Returns ("", false) when no folder has that id.
	MailboxByID func(ctx context.Context, id string) (string, bool)
	// MailboxMetadata reads an IMAP METADATA annotation (RFC 5464) on a mailbox,
	// backing the mboxmetadata Sieve tests (RFC 5490 §4). The annotation is the
	// wire-format entry name (/private/… or /shared/…). ("", false, nil) = absent.
	MailboxMetadata func(ctx context.Context, mailbox, annotation string) (string, bool, error)
	// ServerMetadata reads a server-level METADATA annotation, backing the
	// servermetadata Sieve tests. ("", false, nil) = absent.
	ServerMetadata func(ctx context.Context, annotation string) (string, bool, error)
	// Env overrides the Sieve environment provider for this run. Nil uses the
	// default vnd.yarilo.environment provider; imapsieve events pass an imapEnv
	// exposing the RFC 6785 imap.* items.
	Env interp.Env
}

// Filter executes global-before scripts, then the user's active Sieve script,
// then global-after scripts. Returns nil when no scripts are configured -
// the caller applies implicit keep (deliver to INBOX).
// A Reject in any script stops the chain immediately.
func (e *Engine) Filter(ctx context.Context, opts FilterOptions) (*FilterResult, error) {
	hdr := parseHeaders(opts.MsgRaw)
	pol := &policy{
		maxRedirects:    e.cfg.MaxRedirects,
		folderExists:    opts.FolderExists,
		mailboxByID:     opts.MailboxByID,
		mailboxMetadata: opts.MailboxMetadata,
		serverMetadata:  opts.ServerMetadata,
		hdr:             hdr,
		spamHeader:      e.cfg.SpamStatusHeader,
		spamMax:         e.cfg.SpamMaxValue,
		virusHeader:     e.cfg.VirusStatusHeader,
		virusMax:        e.cfg.VirusMaxValue,
		personal:        e.personalScripts(opts.Username, opts.HomeDir),
		personalExt:     UserExtensions(e.cfg),
		globalExt:       AdminExtensions(e.cfg),
		globalDir:       e.cfg.Global,
	}

	seq := e.newSequence(ctx, opts, hdr, pol, "INBOX")
	for _, script := range e.globalBefore {
		if r, err := seq.run(script); err != nil || r != nil {
			return r, err
		}
	}

	src, _, err := e.store.LoadActiveScript(ctx, opts.Username, opts.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("sieve/engine: load script: %w", err)
	}
	if src == nil && len(e.globalBefore) == 0 && len(e.globalAfter) == 0 {
		return nil, nil
	}
	if src != nil && seq.active {
		sieveOpts := CompileOptions(UserExtensions(e.cfg))
		sieveOpts.Interp.MaxActions = e.cfg.MaxActions
		sieveOpts.Interp.DebugLog = makeDebugLogger(opts.HomeDir)
		script, err := gosieve.Load(bytes.NewReader(src), sieveOpts)
		switch {
		case err != nil:
			slog.Error("sieve: script compile error, skipping user script",
				"user", opts.Username, "err", err)
			seq.active = false
		case CheckExtensions(script, UserExtensions(e.cfg)) != nil:
			slog.Warn("sieve: script uses forbidden extension, skipping",
				"user", opts.Username, "err", CheckExtensions(script, UserExtensions(e.cfg)))
			seq.active = false
		case CheckRedirects(src, e.cfg.MaxRedirects) != nil:
			slog.Warn("sieve: script refused, skipping", "user", opts.Username,
				"err", CheckRedirects(src, e.cfg.MaxRedirects))
			seq.active = false
		default:
			if r, err := seq.run(script); err != nil || r != nil {
				return r, err
			}
		}
	}

	for _, script := range e.globalAfter {
		if r, err := seq.run(script); err != nil || r != nil {
			return r, err
		}
	}
	return seq.result(), nil
}

// sequence carries one implicit keep over the scripts that run on a message,
// as the reference's multiscript run does (#2530).
type sequence struct {
	e          *Engine
	ctx        context.Context
	opts       FilterOptions
	hdr        textproto.MIMEHeader
	pol        *policy
	keepFolder string

	merged FilterResult
	keep   Delivery
	// kept: the keep stands; active: the next script runs; ran: one did.
	kept, active, ran bool
}

func (e *Engine) newSequence(ctx context.Context, opts FilterOptions, hdr textproto.MIMEHeader, pol *policy, keepFolder string) *sequence {
	return &sequence{e: e, ctx: ctx, opts: opts, hdr: hdr, pol: pol, keepFolder: keepFolder,
		keep: Delivery{Folder: "INBOX", Implicit: true, FromKeep: true}, kept: true, active: true}
}

// run executes one script unless the sequence has ended. A keep, explicit or
// implicit, is deferred to the end; without one the sequence ends. A reject
// or an error is returned to end the event.
func (q *sequence) run(script *gosieve.Script) (*FilterResult, error) {
	if !q.active {
		return nil, nil
	}
	r, err := q.e.runScript(q.ctx, script, q.opts, q.hdr, q.pol)
	if err != nil || r.Reject != nil {
		return r, err
	}
	q.ran, q.kept = true, false
	for _, d := range r.Deliveries {
		if d.FromKeep {
			q.keep, q.kept = d, true
			continue
		}
		q.merged.Deliveries = append(q.merged.Deliveries, d)
	}
	r.Deliveries = nil
	q.merged.absorb(r)
	q.active = q.kept
	return nil, nil
}

// result settles the keep once: a store into the keep's folder already
// done stands for it.
func (q *sequence) result() *FilterResult {
	if q.kept && !slices.ContainsFunc(q.merged.Deliveries, func(d Delivery) bool {
		return d.Folder == q.keepFolder || (strings.EqualFold(d.Folder, "INBOX") && strings.EqualFold(q.keepFolder, "INBOX"))
	}) {
		q.merged.Deliveries = append(q.merged.Deliveries, q.keep)
	}
	return &q.merged
}

func (e *Engine) runScript(ctx context.Context, script *gosieve.Script, opts FilterOptions, hdr textproto.MIMEHeader, pol *policy) (*FilterResult, error) {
	msg := interp.MessageStatic{
		Size:       len(opts.MsgRaw),
		Header:     hdr,
		RawMessage: opts.MsgRaw,
	}
	env := interp.EnvelopeStatic{
		From: opts.EnvFrom,
		To:   opts.EnvTo,
		Auth: opts.AuthUser,
	}

	rd := gosieve.NewRuntimeData(script, pol, env, msg)
	rd.DuplicateTracker = e.dupTracker(opts.Username, opts.HomeDir)
	if opts.Env != nil {
		rd.Env = opts.Env
	} else {
		rd.Env = &yariloEnv{username: opts.Username, configItems: e.cfg.Environments}
	}
	rd.PipeExecutor = &pipeExecutor{
		binDir:       e.cfg.PipeBinDir,
		socketDir:    e.cfg.PipeSocketDir,
		timeout:      time.Duration(e.cfg.PipeExecTimeout) * time.Second,
		crlf:         e.cfg.PipeInputEOL != "lf",
		username:     opts.Username,
		envelopeFrom: opts.EnvFrom,
		envelopeTo:   opts.EnvTo,
	}
	rd.FilterExecutor = &filterExecutor{
		binDir:       e.cfg.FilterBinDir,
		socketDir:    e.cfg.FilterSocketDir,
		timeout:      time.Duration(e.cfg.FilterExecTimeout) * time.Second,
		crlf:         e.cfg.FilterInputEOL != "lf",
		username:     opts.Username,
		envelopeFrom: opts.EnvFrom,
		envelopeTo:   opts.EnvTo,
	}
	rd.ExecuteExecutor = &executeExecutor{
		binDir:       e.cfg.ExecuteBinDir,
		socketDir:    e.cfg.ExecuteSocketDir,
		timeout:      time.Duration(e.cfg.ExecuteExecTimeout) * time.Second,
		crlf:         e.cfg.ExecuteInputEOL != "lf",
		username:     opts.Username,
		envelopeFrom: opts.EnvFrom,
		envelopeTo:   opts.EnvTo,
	}
	if err := script.Execute(ctx, rd); err != nil {
		return nil, fmt.Errorf("sieve/engine: execute: %w", err)
	}

	if len(rd.FilteredMessage) > 0 {
		opts.MsgRaw = rd.FilteredMessage
		slog.Info("sieve: filter substituted message", "user", opts.Username, "bytes", len(opts.MsgRaw))
	}

	result := buildResult(rd)
	if len(rd.FilteredMessage) > 0 {
		result.Message = rd.FilteredMessage
	}

	pe := rd.PipeExecutor
	for _, p := range result.Pipes {
		if err := pe.Pipe(ctx, p.ProgramName, p.Args, bytes.NewReader(opts.MsgRaw)); err != nil {
			if p.Try {
				slog.Info("sieve: pipe failed (try)", "user", opts.Username, "program", p.ProgramName, "err", err)
			} else {
				return nil, fmt.Errorf("sieve/engine: pipe %q: %w", p.ProgramName, err)
			}
		} else if p.Try && !p.Copy {
			// Successful :try non-copy pipe takes over delivery; cancel implicit keep.
			result.Deliveries = removeImplicitKeep(result.Deliveries)
		}
	}

	if e.sender != nil {
		// A redirect skipped as a duplicate or a loop, or over the send limit,
		// is not sent. When any redirect that cancelled the implicit keep is
		// skipped, the keep comes back and the message stays where it is, so
		// a skipped address still has a copy even when others went out.
		refusedMove := false
		for _, r := range result.Redirects {
			if !e.redirectOne(ctx, opts, hdr, r.Address) {
				refusedMove = refusedMove || !r.Copy
			}
		}
		if refusedMove && !result.discarded && len(result.Deliveries) == 0 {
			result.Deliveries = append(result.Deliveries, Delivery{Folder: "INBOX", Implicit: true, FromKeep: true})
		}
		for _, resp := range result.VacationReplies {
			if err := e.sender.sendVacation(ctx, e.store, opts, hdr, resp); err != nil {
				slog.Error("sieve: vacation failed", "user", opts.Username, "err", err)
			}
		}
		for _, n := range result.Notifications {
			if err := e.sender.sendNotify(ctx, opts, hdr, n); err != nil {
				slog.Error("sieve: notify failed", "user", opts.Username, "method", n.Method, "err", err)
			}
		}
		for _, rep := range result.Reports {
			if !e.sendLimit.allow(ctx, opts.Username, opts.HomeDir, "report") {
				continue
			}
			if err := e.sender.sendReport(ctx, opts, rep); err != nil {
				slog.Error("sieve: report failed", "user", opts.Username, "to", rep.Target, "err", err)
			}
		}
	}

	return result, nil
}

// personalScripts reads the user's scripts from the store the active one comes from.
func (e *Engine) personalScripts(username, homeDir string) func(context.Context, string) ([]byte, bool, error) {
	if e.store == nil {
		return nil
	}
	return func(ctx context.Context, name string) ([]byte, bool, error) {
		return e.store.GetScript(ctx, username, homeDir, name)
	}
}

func parseHeaders(raw []byte) textproto.MIMEHeader {
	r := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw)))
	hdr, _ := r.ReadMIMEHeader()
	return hdr
}

// policy satisfies interp.SpamVirusChecker so the spamtest / virustest
// extensions resolve against the configured status headers.
var _ interp.SpamVirusChecker = (*policy)(nil)

type policy struct {
	maxRedirects int
	// redirected holds the targets one message has been redirected to, over
	// every script that runs on it.
	redirected      []string
	folderExists    func(ctx context.Context, folder string) (bool, error)
	mailboxByID     func(ctx context.Context, id string) (string, bool)
	mailboxMetadata func(ctx context.Context, mailbox, annotation string) (string, bool, error)
	serverMetadata  func(ctx context.Context, annotation string) (string, bool, error)

	// Spam/virus test backing (RFC 5235). When the configured header is empty
	// or absent from the message, the test reports "not scanned" (tested=false).
	hdr         textproto.MIMEHeader
	spamHeader  string
	spamMax     float64
	virusHeader string
	virusMax    float64

	// personal reads a script of the user's own for include :personal (RFC 6609).
	personal func(ctx context.Context, name string) ([]byte, bool, error)
	// personalExt and globalExt hold a :personal and a :global include (#2290).
	personalExt, globalExt ExtensionSet
	// globalDir is sieve_global, where include :global reads from; "" has none.
	globalDir string
}

var _ interp.ScriptLoader = (*policy)(nil)
var _ interp.IncludeAllower = (*policy)(nil)

// IncludeAllowed gives an included script its location's set, which its ihave
// answers from; nil is every supported extension.
func (p *policy) IncludeAllowed(location string) func(string) bool {
	x := p.personalExt
	if location == "global" {
		x = p.globalExt
	}
	return CompileOptions(x).Interp.Allowed
}

// LoadPersonalScript implements interp.ScriptLoader from the user's store; the
// script is held to the user's set whoever includes it.
func (p *policy) LoadPersonalScript(ctx context.Context, name string) (io.ReadCloser, error) {
	if p.personal == nil {
		return nil, nil
	}
	src, found, err := p.personal(ctx, name)
	if err != nil || !found {
		return nil, err
	}
	return p.checkedInclude(name, src, p.personalExt)
}

// LoadGlobalScript implements interp.ScriptLoader from sieve_global. The name
// is a script name, never a path, so nothing outside that directory is read.
func (p *policy) LoadGlobalScript(_ context.Context, name string) (io.ReadCloser, error) {
	if p.globalDir == "" || !ValidScriptName(name) {
		return nil, nil
	}
	src, err := os.ReadFile(filepath.Join(p.globalDir, name+sieveExt))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sieve/engine: global script %q: %w", name, err)
	}
	return p.checkedInclude(name, src, p.globalExt)
}

// checkedInclude compiles an included script and holds it to its location's
// set before it runs.
func (p *policy) checkedInclude(name string, src []byte, x ExtensionSet) (io.ReadCloser, error) {
	script, err := gosieve.Load(bytes.NewReader(src), CompileOptions(x))
	if err != nil {
		return nil, fmt.Errorf("sieve/engine: included script %q: %w", name, err)
	}
	if err := CheckExtensions(script, x); err != nil {
		return nil, fmt.Errorf("sieve/engine: included script %q: %w", name, err)
	}
	if err := CheckRedirects(src, p.maxRedirects); err != nil {
		return nil, fmt.Errorf("sieve/engine: included script %q: %w", name, err)
	}
	return io.NopCloser(bytes.NewReader(src)), nil
}

// SpamScore implements interp.SpamVirusChecker: it reads the configured spam
// header and normalises the raw value against spamMax. A tested message maps
// onto the graded 1..10 scale (RFC 5235 §2.1 - "0" is reserved for "not
// tested"); with :percent (spamtestplus) it maps onto 0..100 instead.
func (p *policy) SpamScore(_ context.Context, percent bool) (string, bool) {
	return normalizeScore(p.hdr, p.spamHeader, p.spamMax, percent, 10)
}

// VirusScore implements interp.SpamVirusChecker: it reads the configured virus
// header and normalises onto the graded 1..5 scale (RFC 5235 §3.1 - "0" is
// reserved for "not tested", 1 = clean, 5 = definitely a virus).
func (p *policy) VirusScore(_ context.Context) (string, bool) {
	return normalizeScore(p.hdr, p.virusHeader, p.virusMax, false, 5)
}

// normalizeScore reads header from hdr, parses its leading numeric value, and
// maps the raw/max ratio onto the RFC 5235 scale: a *tested* message grades
// onto 1..maxGrade (1 = clean, maxGrade = certain), matching the reference's
// `1 + rint(norm*(maxGrade-1))`; with percent it maps onto 0..100. "0" is
// reserved for "not tested", so an untested / unconfigured / unparsable header
// returns ("0", false) - never a tested value of 0.
func normalizeScore(hdr textproto.MIMEHeader, header string, max float64, percent bool, maxGrade int) (string, bool) {
	if header == "" || hdr == nil {
		return "0", false
	}
	raw := hdr.Get(header)
	if raw == "" {
		return "0", false
	}
	val, err := parseLeadingFloat(raw)
	if err != nil {
		return "0", false
	}
	ratio := val / max
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	if percent {
		return strconv.Itoa(int(math.Round(ratio * 100))), true
	}
	return strconv.Itoa(int(math.Round(1 + ratio*float64(maxGrade-1)))), true
}

// parseLeadingFloat extracts the leading signed float from s (e.g. "5.3 / 10"
// → 5.3), tolerating trailing text that spam scanners append.
func parseLeadingFloat(s string) (float64, error) {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) {
		c := s[end]
		if (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '+' {
			end++
			continue
		}
		break
	}
	if end == 0 {
		return 0, fmt.Errorf("sieve: no numeric prefix in %q", s)
	}
	return strconv.ParseFloat(s[:end], 64)
}

// RedirectAllowed counts every redirect of the message, :copy and :list
// included; a repeat of a target already redirected to is not counted.
func (p *policy) RedirectAllowed(_ context.Context, _ *interp.RuntimeData, target string) (bool, error) {
	for _, t := range p.redirected {
		if sameRedirectTarget(t, target) {
			return true, nil
		}
	}
	if len(p.redirected) >= p.maxRedirects {
		return false, fmt.Errorf("sieve/policy: number of redirect actions exceeds policy limit (%d > %d)",
			len(p.redirected)+1, p.maxRedirects)
	}
	p.redirected = append(p.redirected, target)
	return true, nil
}

func (p *policy) MailboxExists(ctx context.Context, folder string) (bool, error) {
	if p.folderExists == nil {
		return false, nil
	}
	return p.folderExists(ctx, folder)
}

// MailboxByID implements interp.MailboxIDChecker (RFC 9042): it resolves a
// MAILBOXID to the folder that carries it, backing fileinto :mailboxid and the
// mailboxidexists test. Returns ("", false) when unresolved or unavailable.
func (p *policy) MailboxByID(ctx context.Context, id string) (string, bool) {
	if p.mailboxByID == nil {
		return "", false
	}
	return p.mailboxByID(ctx, id)
}

// GetMailboxMetadata implements interp.MetadataChecker (RFC 5490 §4): it reads a
// mailbox-scoped IMAP METADATA annotation, backing the mboxmetadata tests.
func (p *policy) GetMailboxMetadata(ctx context.Context, mailbox, annotation string) (string, bool, error) {
	if p.mailboxMetadata == nil {
		return "", false, nil
	}
	return p.mailboxMetadata(ctx, mailbox, annotation)
}

// GetServerMetadata implements interp.MetadataChecker (RFC 5490 §4): it reads a
// server-scoped IMAP METADATA annotation, backing the servermetadata tests.
func (p *policy) GetServerMetadata(ctx context.Context, annotation string) (string, bool, error) {
	if p.serverMetadata == nil {
		return "", false, nil
	}
	return p.serverMetadata(ctx, annotation)
}

func buildResult(d *interp.RuntimeData) *FilterResult {
	result := &FilterResult{}
	for _, act := range d.AppliedActions {
		switch a := act.(type) {
		case interp.ActionReject:
			return &FilterResult{Reject: &RejectErr{Reason: a.Reason}}
		case interp.ActionEReject:
			return &FilterResult{Reject: &RejectErr{Enhanced: true, Reason: a.Reason}}
		case interp.ActionDiscard:
			result.discarded = true
		case interp.ActionFileInto:
			result.Deliveries = append(result.Deliveries, Delivery{
				Folder:     a.Mailbox,
				Flags:      []string(a.Flags),
				Create:     a.Create,
				SpecialUse: a.SpecialUse,
			})
		case interp.ActionKeep:
			result.Deliveries = append(result.Deliveries, Delivery{
				Folder:   "INBOX",
				Flags:    []string(a.Flags),
				Implicit: a.Implicit,
				FromKeep: true,
			})
		case interp.ActionRedirect:
			if a.ListName != "" {
				continue
			}
			result.addRedirect(Redirect{Address: a.Address, Copy: a.Copy})
		case interp.ActionNotify:
			result.Notifications = append(result.Notifications, a)
		case interp.ActionReport:
			result.Reports = append(result.Reports, a)
		case interp.ActionPipe:
			result.Pipes = append(result.Pipes, PipeAction{
				ProgramName: a.ProgramName,
				Args:        a.Args,
				Copy:        a.Copy,
				Try:         a.Try,
			})
		}
	}
	for _, resp := range d.VacationResponses {
		result.VacationReplies = append(result.VacationReplies, resp)
	}
	return result
}

func (r *FilterResult) absorb(other *FilterResult) {
	if other == nil {
		return
	}
	r.Deliveries = append(r.Deliveries, other.Deliveries...)
	for _, rd := range other.Redirects {
		r.addRedirect(rd)
	}
	r.Pipes = append(r.Pipes, other.Pipes...)
	r.VacationReplies = append(r.VacationReplies, other.VacationReplies...)
	r.Notifications = append(r.Notifications, other.Notifications...)
	r.Reports = append(r.Reports, other.Reports...)
	if other.Message != nil {
		r.Message = other.Message
	}
}

func removeImplicitKeep(deliveries []Delivery) []Delivery {
	out := deliveries[:0]
	for _, d := range deliveries {
		if !d.Implicit {
			out = append(out, d)
		}
	}
	return out
}

// dupTracker returns the duplicate-test backend for a user, selected by
// sieve_duplicate_driver: "file" (home-dir file, cross-pod on shared storage),
// "memory" (per-process), or "redis" (the sieve_duplicate dict). A "file"
// driver with no home directory (unit tests) falls back to memory, as does a
// "redis" driver with no configured dict.
func (e *Engine) dupTracker(username, homeDir string) interp.DuplicateTracker {
	inner := e.dupTrackerBackend(username, homeDir)
	return clampedDuplicateTracker{inner: inner, maxSeconds: uint32(e.cfg.DuplicateMaxPeriod)} //nolint:gosec
}

func (e *Engine) dupTrackerBackend(username, homeDir string) interp.DuplicateTracker {
	switch e.cfg.DuplicateDriver {
	case "redis":
		if e.dupDict != nil {
			return NewDictDuplicateTracker(e.dupDict, username)
		}
		slog.Warn("sieve: sieve_duplicate_driver=redis but no sieve_duplicate dict; using in-memory dedup", "user", username)
	case "memory":
		// handled by the shared fallback below
	default: // "file" (and empty)
		if homeDir != "" {
			return NewFileDuplicateTracker(username, homeDir, e.cfg.DuplicateFile, e.locker)
		}
	}
	fresh := interp.NewMemoryDuplicateTracker()
	v, _ := e.dupTrackers.LoadOrStore(username, fresh)
	if t, ok := v.(*interp.MemoryDuplicateTracker); ok {
		return t
	}
	return fresh
}
