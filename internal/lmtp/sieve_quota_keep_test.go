package lmtp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	goSmtp "github.com/emersion/go-smtp"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/internal/sieve"
	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// A message of about 6 kB: one copy fits a 10 kB limit, two do not.
var bigMsg = "From: bob@ext.test\r\nTo: alice@example.com\r\nSubject: big\r\n\r\n" +
	strings.Repeat(strings.Repeat("x", 76)+"\r\n", 80)

var quotaDrivers = []struct {
	name string
	new  func() mailbox.MailboxBackend
}{
	{"maildir", func() mailbox.MailboxBackend { return maildir.New() }},
	{"sdbox", func() mailbox.MailboxBackend { return dboxv2.New() }},
	{"mdbox", func() mailbox.MailboxBackend { return mdbox.New() }},
}

// sieveQuotaCase is one delivery to alice, who runs script under rules.
type sieveQuotaCase struct {
	rules    []string
	script   string
	tempfail bool
	public   bool            // a public namespace "Public/" in its own maildir store
	warnings []quota.Warning // the quota_warning rules
	noScript bool            // alice has no script
	pipes    bool            // the pipe extension, with the programs ok and fail
	refuse   bool            // the relay refuses every recipient
	// failFirst: every save of the first delivery fails; the same message is
	// then delivered again with the saves working.
	failFirst bool
	// nullSender delivers with MAIL FROM:<>, as a bounce or an auto-reply comes.
	nullSender bool
}

type sieveQuotaResult struct {
	reply     string
	copies    map[string]int // folder -> messages
	public    map[string]int // public folder -> messages
	redirects string
	warnings  int      // quota warnings fired
	logs      string   // the server's log
	replies   []string // every delivery's reply, failFirst's first
	counted   float64  // folders counted for the quota, over the deliveries
	folders   int      // the folders of alice's mailbox
}

// foldersCounted is every folder count the quota has made so far.
func foldersCounted(t *testing.T) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var n float64
	for _, mf := range mfs {
		if mf.GetName() == "mailbox_folder_count_rows_total" {
			for _, m := range mf.GetMetric() {
				n += m.GetCounter().GetValue()
			}
		}
	}
	return n
}

// syncBuffer is a log sink the server's goroutines write to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *syncBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// countFolders is the number of messages in each non-empty folder of mb.
func countFolders(t *testing.T, mb mailbox.Box) map[string]int {
	t.Helper()
	out := map[string]int{}
	entries, err := mb.ListFolders()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		f, err := mb.Folder(e.Name, 0)
		if err != nil {
			continue
		}
		msgs, err := mb.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) > 0 {
			out[e.Name] = len(msgs)
		}
	}
	return out
}

func runSieveQuota(t *testing.T, driver string, newBox func() mailbox.MailboxBackend, c sieveQuotaCase) sieveQuotaResult {
	t.Helper()
	relay := &replyRelay{refuse: c.refuse}
	rs := goSmtp.NewServer(relay)
	rs.Domain = "relay.test"
	rl, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go rs.Serve(rl) //nolint:errcheck
	t.Cleanup(func() { rs.Close() })

	dir := t.TempDir()
	home := filepath.Join(dir, "alice@example.com")
	info := &mailbox.UserInfo{Username: "alice@example.com", Home: home, Driver: driver, QuotaRules: c.rules}
	box := newBox().OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	st := sieve.NewScriptStore("fs", "", nil, nil)
	ctx := context.Background()
	if !c.noScript {
		if err := st.SaveScript(ctx, info.Username, home, "s", []byte(c.script)); err != nil {
			t.Fatal(err)
		}
		if err := st.SetActive(ctx, info.Username, home, "s"); err != nil {
			t.Fatal(err)
		}
	}
	scfg := config.Defaults().Sieve
	scfg.Enabled = true
	scfg.SubmissionHost, scfg.SubmissionSSL, scfg.SubmissionTimeout = rl.Addr().String(), "no", 5
	if c.pipes {
		bin := filepath.Join(dir, "pipe-bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{"ok": "#!/bin/sh\ncat >/dev/null\n", "fail": "#!/bin/sh\ncat >/dev/null\nexit 1\n"} {
			if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil { //nolint:gosec
				t.Fatal(err)
			}
		}
		scfg.PipeBinDir, scfg.PipeSocketDir, scfg.GlobalExtensions = bin, "", nil
	}

	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	publicDir := filepath.Join(dir, "public")
	var namespaces []config.NamespaceConfig
	if c.public {
		namespaces = []config.NamespaceConfig{
			{Type: "personal", Prefix: "", Separator: "/"},
			{Type: "public", Prefix: "Public/", Separator: "/", Location: "maildir:" + publicDir},
		}
	}

	srv := New(testOpts(Options{
		Hostname:    "lmtp.test",
		Namespaces:  namespaces,
		QuotaPolicy: quota.Policy{Warnings: c.warnings},
		Config:      config.LMTPProtocolConfig{ReadTimeout: 5, WriteTimeout: 5, QuotaFullTempfail: c.tempfail},
		Mailbox:     newBox(),
		Index:       fileindex.New(),
		Resolver:    &mailbox.Resolver{Root: dir, HomeTemplate: "%d/%n"},
		QuotaEngine: true,
		SieveEngine: sieve.New(scfg, nil, nil, nil),
		UserdbLookup: func(_ context.Context, user string) (*mailbox.UserInfo, error) {
			u := *info
			return &u, nil
		},
	}))
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	go func() { _ = srv.Serve(ln) }()

	var replies []string
	countedBefore := foldersCounted(t)
	send := func() {
		conn, sc := dialLMTP(t, ln.Addr().String())
		defer conn.Close() //nolint:errcheck
		sendLHLO(t, conn, sc)
		from := "bob@ext.test"
		if c.nullSender {
			from = ""
		}
		resp := deliver(t, conn, sc, from, "alice@example.com", bigMsg)
		if len(resp) == 0 {
			t.Fatal("no reply to DATA")
		}
		replies = append(replies, resp[0])
	}
	if c.failFirst {
		orig := saveOne
		saveOne = func(*mailops.Ops, mailbox.Box, string, io.ReadSeeker, int64, string, string, []string) (uint32, mailbox.Folder, [16]byte, error) {
			return 0, mailbox.Folder{}, [16]byte{}, errors.New("injected write failure")
		}
		send()
		saveOne = orig
	}
	send()

	res := sieveQuotaResult{reply: replies[len(replies)-1], replies: replies, redirects: relay.to(),
		warnings: strings.Count(logs.String(), "quota warning crossed"), logs: logs.String(), counted: foldersCounted(t) - countedBefore}
	ub := newBox().OpenUser(info)
	defer ub.Close() //nolint:errcheck
	idx := fileindex.New().OpenUser(info)
	defer idx.Close() //nolint:errcheck
	own := mailboxbase.Open(ub, idx)
	res.copies = countFolders(t, own)
	if entries, err := own.ListFolders(); err == nil {
		res.folders = len(entries)
	}
	if c.public {
		pi := &mailbox.UserInfo{Username: info.Username, Home: home, MailPath: publicDir}
		pb := maildir.New().OpenUser(pi)
		defer pb.Close() //nolint:errcheck
		pidx := fileindex.New().OpenUser(pi)
		defer pidx.Close() //nolint:errcheck
		res.public = countFolders(t, mailboxbase.Open(pb, pidx))
	}
	return res
}

func total(copies map[string]int) int {
	n := 0
	for _, c := range copies {
		n += c
	}
	return n
}

// A folder rule leaves Other no room: the script's save there is refused, so
// nothing the script saved stays and the message is kept in INBOX once.
func TestASieveSaveRefusedByItsFolderRuleKeepsTheMessageInInbox(t *testing.T) {
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
				rules:  []string{"*:storage=10K", "Other:storage=1K"},
				script: `require ["fileinto", "mailbox"]; fileinto "INBOX"; fileinto :create "Other";`,
			})
			if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || total(r.copies) != 1 {
				t.Fatalf("reply %q, copies %v; want 250 and one copy, in INBOX", r.reply, r.copies)
			}
		})
	}
}

// Two folders each fit one copy and not both: the copies of one delivery are
// counted together, so the script's saves give way to one copy in INBOX.
func TestTwoSieveCopiesOverTheLimitTogetherLeaveOneInInbox(t *testing.T) {
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
				rules:  []string{"*:storage=10K"},
				script: `require ["fileinto", "mailbox"]; fileinto :create "A"; fileinto :create "B";`,
			})
			if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || total(r.copies) != 1 {
				t.Fatalf("reply %q, copies %v; want 250 and one copy, in INBOX", r.reply, r.copies)
			}
		})
	}
}

// When the default folder has no room either, the delivery is refused with the
// quota answer and the mailbox holds nothing.
func TestADeliveryWhoseDefaultFolderIsFullLeavesNothing(t *testing.T) {
	for _, d := range quotaDrivers {
		for _, tempfail := range []bool{false, true} {
			want := "552"
			if tempfail {
				want = "452"
			}
			t.Run(d.name+"/"+want, func(t *testing.T) {
				r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
					rules:    []string{"*:storage=10K", "INBOX:storage=1K"},
					script:   `require ["fileinto", "mailbox"]; fileinto :create "Other"; keep;`,
					tempfail: tempfail,
				})
				if !strings.HasPrefix(r.reply, want) || total(r.copies) != 0 {
					t.Fatalf("reply %q, copies %v; want %s and no copy", r.reply, r.copies, want)
				}
			})
		}
	}
}

// A save that fails after its check, past one already written, removes that
// one: the message is kept in INBOX once and never answered with a copy left
// behind a refusal.
func TestAFailedSieveSaveRemovesTheCopiesAlreadyWritten(t *testing.T) {
	for _, d := range quotaDrivers {
		for _, keepFails := range []bool{false, true} {
			name := d.name + "/keep-saves"
			if keepFails {
				name = d.name + "/keep-fails"
			}
			t.Run(name, func(t *testing.T) {
				saves := 0
				orig := saveOne
				saveOne = func(ops *mailops.Ops, box mailbox.Box, folder string, r io.ReadSeeker, size int64, username, from string, flags []string) (uint32, mailbox.Folder, [16]byte, error) {
					saves++
					if folder == "Other" || (keepFails && saves > 2) {
						return 0, mailbox.Folder{}, [16]byte{}, errors.New("injected write failure")
					}
					return orig(ops, box, folder, r, size, username, from, flags)
				}
				t.Cleanup(func() { saveOne = orig })
				r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
					rules:  []string{"*:storage=100K"},
					script: `require ["fileinto", "mailbox"]; fileinto "INBOX"; fileinto :create "Other";`,
				})
				if keepFails {
					if strings.HasPrefix(r.reply, "2") || total(r.copies) != 0 {
						t.Fatalf("reply %q, copies %v; want a refusal and no copy", r.reply, r.copies)
					}
					return
				}
				if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || total(r.copies) != 1 {
					t.Fatalf("reply %q, copies %v; want 250 and one copy, in INBOX", r.reply, r.copies)
				}
			})
		}
	}
}

// A redirect and a keep beside a fileinto the quota refuses: the redirect goes
// once, and the message is kept once.
func TestARedirectAndKeepBesideARefusedFileintoNeitherRepeatNorVanish(t *testing.T) {
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
				rules:  []string{"*:storage=10K", "Other:storage=1K"},
				script: `require ["fileinto", "mailbox"]; redirect "carol@ext.test"; keep; fileinto :create "Other";`,
			})
			if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || total(r.copies) != 1 || r.redirects != "carol@ext.test" {
				t.Fatalf("reply %q, copies %v, redirected to %q; want 250, one copy in INBOX, one redirect", r.reply, r.copies, r.redirects)
			}
		})
	}
}

// A copy in a public folder is not the recipient's to count: beside it the
// script's own keep fits, and both copies are saved.
func TestAPublicCopyIsNotCountedInTheRecipientsQuota(t *testing.T) {
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
				rules:  []string{"*:storage=10K"},
				script: `require ["fileinto", "mailbox"]; fileinto :create "Public/News"; keep;`,
				public: true,
			})
			if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || total(r.copies) != 1 || r.public["News"] != 1 {
				t.Fatalf("reply %q, own %v, public %v; want 250, one copy in INBOX and one in Public/News", r.reply, r.copies, r.public)
			}
		})
	}
}

// A delivery fires a quota warning once, for what it wrote: not twice for one
// copy, and not for copies a refused plan never wrote.
func TestAQuotaWarningFiresOnceForWhatTheDeliveryWrote(t *testing.T) {
	cases := []struct {
		name, rule, script string
		percent, want      int
	}{
		// One copy of about 6 kB takes 10 kB past 50 %: one warning.
		{"one-copy", "*:storage=10K", `keep;`, 50, 1},
		// A and B fit 13 kB and pass 85 %; C does not, so the plan gives way
		// to one copy in INBOX, under 85 %: no warning.
		{"refused-plan", "*:storage=13K", `require ["fileinto", "mailbox"]; fileinto :create "A"; fileinto :create "B"; fileinto :create "C";`, 85, 0},
	}
	for _, d := range quotaDrivers {
		for _, c := range cases {
			t.Run(d.name+"/"+c.name, func(t *testing.T) {
				r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{rules: []string{c.rule}, script: c.script,
					warnings: []quota.Warning{{Name: "w", Resource: "storage", Threshold: "over", Percentage: c.percent}}})
				if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || total(r.copies) != 1 || r.warnings != c.want {
					t.Fatalf("reply %q, copies %v, warnings %d; want 250, one copy in INBOX, %d warning(s)", r.reply, r.copies, r.warnings, c.want)
				}
			})
		}
	}
}

// A full mailbox whose script replies and keeps: the keep is refused, so the
// delivery is refused and the reply is not sent. With room, the same script
// sends it, so the test sees a reply that goes out.
func TestARefusedDeliverySendsNoVacationReply(t *testing.T) {
	script := `require "vacation"; vacation :days 1 "away"; keep;`
	for _, d := range quotaDrivers {
		t.Run(d.name+"/full", func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{rules: []string{"*:storage=1K"}, script: script})
			if !strings.HasPrefix(r.reply, "552") || total(r.copies) != 0 || r.redirects != "" {
				t.Fatalf("reply %q, copies %v, sent to %q; want 552, no copy, nothing sent", r.reply, r.copies, r.redirects)
			}
		})
		t.Run(d.name+"/room", func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{rules: []string{"*:storage=100K"}, script: script})
			if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || r.redirects != "bob@ext.test" {
				t.Fatalf("reply %q, copies %v, sent to %q; want 250, one copy, the reply to bob", r.reply, r.copies, r.redirects)
			}
		})
	}
}

// A message from the null sender gets no vacation reply (RFC 5230 4.6), and the
// rest of the script still runs: the fileinto after the vacation files it.
func TestAVacationToTheNullSenderStillFilesTheMessage(t *testing.T) {
	script := `require ["vacation", "fileinto", "mailbox"]; vacation :days 1 "away"; fileinto :create "Kept";`
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{rules: []string{"*:storage=100K"}, script: script, nullSender: true})
			if !strings.HasPrefix(r.reply, "250") || r.copies["Kept"] != 1 || r.copies["INBOX"] != 0 || r.redirects != "" {
				t.Fatalf("reply %q, copies %v, sent to %q; want 250, one copy in Kept, none in INBOX, nothing sent", r.reply, r.copies, r.redirects)
			}
			if strings.Contains(r.logs, "level=ERROR") {
				t.Fatalf("an ERROR line in the log:\n%s", r.logs)
			}
		})
	}
}

// A full mailbox whose script only redirects stores nothing, so its quota has
// nothing to refuse: the message is forwarded and the delivery accepted.
func TestAFullMailboxThatOnlyRedirectsForwards(t *testing.T) {
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
				rules: []string{"*:storage=1K"}, script: `redirect "carol@ext.test";`})
			if !strings.HasPrefix(r.reply, "250") || total(r.copies) != 0 || r.redirects != "carol@ext.test" {
				t.Fatalf("reply %q, copies %v, redirected to %q; want 250, no copy, one redirect", r.reply, r.copies, r.redirects)
			}
		})
	}
}

// Every save fails and there is no way out: the delivery is deferred and the
// script sends nothing; the retry sends its redirect once.
func TestAFailedDeliverySendsNothingAndItsRetrySendsOnce(t *testing.T) {
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
				rules:     []string{"*:storage=100K"},
				script:    `require "copy"; redirect :copy "carol@ext.test"; keep;`,
				failFirst: true,
			})
			if !strings.HasPrefix(r.replies[0], "4") {
				t.Fatalf("first reply %q; want a temporary failure", r.replies[0])
			}
			if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || total(r.copies) != 1 || r.redirects != "carol@ext.test" {
				t.Fatalf("retry reply %q, copies %v, redirected to %q; want 250, one copy, one redirect over both", r.reply, r.copies, r.redirects)
			}
		})
	}
}

// The script's save is refused and the message falls back to the default
// folder: the delivery is accepted, so its redirect goes out, once.
func TestAFallbackDeliverySendsTheRedirectOnce(t *testing.T) {
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
				rules:  []string{"*:storage=100K", "Other:storage=1K"},
				script: `require ["copy", "fileinto", "mailbox"]; redirect :copy "carol@ext.test"; fileinto :create "Other";`,
			})
			if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || total(r.copies) != 1 || r.redirects != "carol@ext.test" {
				t.Fatalf("reply %q, copies %v, redirected to %q; want 250, one copy in INBOX, one redirect", r.reply, r.copies, r.redirects)
			}
		})
	}
}

// A script that only redirects, and the redirect does not go out: the
// message is kept in the default folder and the delivery accepted.
func TestARedirectThatDidNotGoOutKeepsTheMessage(t *testing.T) {
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{
				rules: []string{"*:storage=100K"}, script: `redirect "carol@ext.test";`, refuse: true})
			if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || total(r.copies) != 1 {
				t.Fatalf("reply %q, copies %v; want 250 and one copy in INBOX", r.reply, r.copies)
			}
		})
	}
}

// A delivery with no script counts the account's usage once: each folder
// once.
func TestADeliveryWithoutAScriptCountsTheUsageOnce(t *testing.T) {
	for _, d := range quotaDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{rules: []string{"*:storage=100K"}, noScript: true})
			if !strings.HasPrefix(r.reply, "250") || r.copies["INBOX"] != 1 || r.folders == 0 || r.counted != float64(r.folders) {
				t.Fatalf("reply %q, copies %v, folders counted %v of %d; want 250, one copy, each folder counted once", r.reply, r.copies, r.counted, r.folders)
			}
		})
	}
}

// A pipe without :try whose program fails is an error of the script, logged
// as one. It runs once the delivery is accepted, so the saves the script made
// stand; with none, the message is kept in the default folder. A pipe that
// runs takes the message over, and a :try pipe that fails is only noted.
func TestAFailedPipeAfterTheSaves(t *testing.T) {
	cases := []struct {
		name, script string
		copies       map[string]int
		errLogged    bool
	}{
		{"fails-alone", `require "vnd.yarilo.pipe"; pipe "fail";`, map[string]int{"INBOX": 1}, true},
		{"fails-beside-fileinto", `require ["vnd.yarilo.pipe", "fileinto", "mailbox"]; pipe "fail"; fileinto :create "Other";`, map[string]int{"Other": 1}, true},
		{"try-fails", `require "vnd.yarilo.pipe"; pipe :try "fail";`, map[string]int{"INBOX": 1}, false},
		{"runs", `require "vnd.yarilo.pipe"; pipe "ok";`, map[string]int{}, false},
	}
	for _, d := range quotaDrivers {
		for _, c := range cases {
			t.Run(d.name+"/"+c.name, func(t *testing.T) {
				r := runSieveQuota(t, d.name, d.new, sieveQuotaCase{rules: []string{"*:storage=100K"}, script: c.script, pipes: true})
				errLogged := strings.Contains(r.logs, `level=ERROR msg="sieve: pipe failed"`)
				if !strings.HasPrefix(r.reply, "250") || !maps.Equal(r.copies, c.copies) || errLogged != c.errLogged {
					t.Fatalf("reply %q, copies %v, error logged %v; want 250, copies %v, error logged %v",
						r.reply, r.copies, errLogged, c.copies, c.errLogged)
				}
			})
		}
	}
}
