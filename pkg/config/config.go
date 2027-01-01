package config

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"

	"github.com/yarilomail/yarilo/v2/pkg/build"
	"github.com/yarilomail/yarilo/v2/pkg/filelock"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
	"github.com/yarilomail/yarilo/v2/pkg/redisopt"
	"github.com/yarilomail/yarilo/v2/pkg/sockaddr"
	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
	"github.com/yarilomail/yarilo/v2/pkg/userfmt"
)

// Config is the top-level yarilo configuration.
type Config struct {
	Mode string `koanf:"mode"` // legacy single-binary; ignored by multi-process binaries
	// Hostname is what this installation calls itself: the domain part of a
	// synthesised Message-ID, the LHLO banner, the Received header.
	//
	// One key rather than one per consumer. There were four consumers and no
	// source: the backend LMTP filled nothing, so the Message-ID came out at a
	// literal, and a top-level `hostname` in values-sandbox.yaml was read by
	// nothing at all (#1506).
	//
	// Default: os.Hostname(). A literal would be wrong on every deployment
	// equally, which reads as a setting nobody has to think about.
	Hostname string `koanf:"hostname"`
	// ChartVersion is written by the chart. Compared at load against the
	// version the binary was built from, and never read for anything else.
	ChartVersion string `koanf:"chart_version"`
	// ConfigSchemaVersion is the chart's statement of which config keys its
	// templates render. Zero means a chart from before this existed.
	ConfigSchemaVersion int                          `koanf:"config_schema_version"`
	General             GeneralConfig                `koanf:"general"`
	Services            ServicesConfig               `koanf:"services"`
	Protocol            ProtocolConfig               `koanf:"protocol"`
	Auth                AuthConfig                   `koanf:"auth"`
	InternalTLS         InternalTLSConfig            `koanf:"internal_tls"`
	AuthService         AuthServiceConfig            `koanf:"auth_service"`
	WardenService       WardenServiceConfig          `koanf:"warden_service"`
	DirectorService     DirectorServiceConfig        `koanf:"director_service"`
	BackendRegister     BackendRegisterConfig        `koanf:"backend_register"`
	IMAPLoginService    IMAPLoginServiceConfig       `koanf:"imap_login_service"`
	POP3LoginService    POP3LoginServiceConfig       `koanf:"pop3_login_service"`
	JMAPLoginService    JMAPLoginServiceConfig       `koanf:"jmap_login_service"`
	JMAPService         JMAPServiceConfig            `koanf:"jmap_service"`
	SubmissionLoginSvc  SubmissionLoginServiceConfig `koanf:"submission_login_service"`
	LMTPLoginService    LMTPLoginServiceConfig       `koanf:"lmtp_login_service"`
	LocksService        LocksServiceConfig           `koanf:"locks_service"`
	FTS                 FTSConfig                    `koanf:"fts"`
	AuthClient          AuthClientConfig             `koanf:"auth_client"`
	Threading           ThreadingConfig              `koanf:"threading"`
	LocksClient         LocksClientConfig            `koanf:"locks_client"`
	Storage             StorageConfig                `koanf:"storage"`
	Namespaces          []NamespaceConfig            `koanf:"namespaces"`
	// ACL is shared across protocols (IMAP RFC 4314, LMTP, POP3),
	// so it lives at the top level rather than under protocol.imap.
	ACL                     ACLConfig                     `koanf:"acl"`
	Quota                   QuotaConfig                   `koanf:"quota"`
	Dicts                   map[string]DictConfig         `koanf:"dicts"`
	DictService             DictServiceConfig             `koanf:"dict_service"`
	BackendAPI              BackendAPIConfig              `koanf:"backend_api"`
	QuotaStatus             QuotaStatusConfig             `koanf:"quota_status"`
	SASLLogin               SASLLoginConfig               `koanf:"sasl_login"`
	Login                   LoginConfig                   `koanf:"login"`
	Sieve                   SieveConfig                   `koanf:"sieve"`
	Welcome                 WelcomeConfig                 `koanf:"welcome"`
	ManageSieveLoginService ManageSieveLoginServiceConfig `koanf:"managesieve_login_service"`
	Telemetry               TelemetryConfig               `koanf:"telemetry"`
	Log                     LogConfig                     `koanf:"log"`
	Master                  MasterConfig                  `koanf:"master"`
}

// MasterConfig is yarilo-master's: the supervisor of the FreeBSD port, which
// starts the components in order and starts again one that dies (#2715).
// Kubernetes and the Linux packages do not run it.
type MasterConfig struct {
	// Components are the processes to run, in start order; they stop in
	// reverse. Each is yarilo-<name> in LibexecDir. An unknown name or a
	// missing binary stops the start.
	Components []string `koanf:"master_components"`
	// LibexecDir holds the component binaries. It and they must be root's
	// and not writable by group or others.
	LibexecDir string `koanf:"master_libexec_dir"`
	// RunDir holds the components' sockets, their pid files, the lock and
	// the control socket.
	RunDir string `koanf:"master_run_dir"`
	// EnvDir holds the optional auth.env and dict.env, root's with mode 0600;
	// each reaches only its own component.
	EnvDir string `koanf:"master_env_dir"`
	// LogPath is a directory, one <name>.log per component, or "syslog".
	LogPath string `koanf:"master_log_path"`
	// SyslogFacility is the facility with LogPath "syslog".
	SyslogFacility string `koanf:"master_syslog_facility"`
	// StopTimeout is how many seconds a component has to exit on SIGTERM
	// before it is killed.
	StopTimeout int `koanf:"master_stop_timeout"`
	// The users of the five roles, yarilo by default: the FreeBSD port makes
	// that one user and may add one for the login proxies (bug 301181). None
	// may be root.
	User         string `koanf:"master_user"`
	AuthUser     string `koanf:"master_auth_user"`
	LoginUser    string `koanf:"master_login_user"`
	DeliveryUser string `koanf:"master_delivery_user"`
	// LogUser runs the log process and owns the log directory; no component
	// that handles mail can rewrite the logs.
	LogUser string `koanf:"master_log_user"`
	// TelemetryPort is the supervisor's own; each component's is this plus
	// a fixed offset.
	TelemetryPort int `koanf:"master_telemetry_port"`
	// Environment is added to every component's environment, which holds
	// nothing else of the supervisor's.
	Environment map[string]string `koanf:"master_environment"`
}

// SieveConfig controls per-user Sieve email filtering (RFC 5228) in the LMTP delivery path.
type SieveConfig struct {
	// ScriptsLockTTL: seconds of lease of a user's Sieve scripts lock; a held
	// lock renews it every third. Unset 5.
	ScriptsLockTTL int `koanf:"sieve_scripts_lock_ttl"`
	// ScriptsLockWait: seconds a Sieve lock request waits for another
	// session's hold; 0 does not wait. Below ScriptsLockTTL. Unset 3.
	ScriptsLockWait int `koanf:"sieve_scripts_lock_wait"`
	// Enabled activates Sieve script execution during LMTP delivery.
	Enabled bool `koanf:"sieve_enabled"`
	// MaxScriptSize is the maximum compiled script size in bytes. Default: 65536.
	MaxScriptSize int `koanf:"sieve_max_script_size"`
	// MaxRedirects caps a message's redirects, :copy and :list included; 0 forbids redirect. Default: 32.
	MaxRedirects int `koanf:"sieve_max_redirects"`
	// SendRateLimit caps the mail a mailbox's Sieve sends in a clock hour,
	// every recipient of redirect, vacation, notify and report counted; over it the
	// send is refused. 0 = off. Default: 0. Counted where the duplicate test
	// keeps its state: a home-dir file, or the sieve_duplicate dict on the
	// redis driver.
	SendRateLimit int `koanf:"sieve_send_rate_limit"`
	// RedirectDuplicatePeriod is how long, in seconds, a forward is
	// remembered: the same message to the same address within it is not
	// sent again. 0 = not remembered. Default: 43200 (12 hours).
	RedirectDuplicatePeriod int `koanf:"sieve_redirect_duplicate_period"`
	// FromEnvelopeRecipient lets mail Sieve writes itself (vacation without
	// :from, notify, report) come from the address the message was delivered
	// to when that is not the login or an identity alias - an alias of another
	// domain. Off: such mail comes from the login. A script's :from never
	// gets past the login and the identity aliases, set or not.
	FromEnvelopeRecipient bool `koanf:"sieve_from_envelope_recipient"`
	// MaxScripts caps a user's stored scripts; replacing one adds none. 0 = unlimited.
	MaxScripts int `koanf:"sieve_max_num_scripts"`
	// MaxStorage caps the bytes of a user's stored scripts. 0 = unlimited.
	MaxStorage int `koanf:"sieve_max_storage"`
	// MaxActions caps the total actions a single script may apply
	// (fileinto, redirect, keep, ...). 0 = unlimited. Default: 32.
	MaxActions int `koanf:"sieve_max_actions"`
	// DuplicateMaxPeriod caps the duplicate test's tracking period in seconds;
	// a larger :seconds is clamped (RFC 7352 §7). 0 = no limit. Default: 604800 (7 days).
	DuplicateMaxPeriod int `koanf:"sieve_duplicate_max_period"`
	// DuplicateDriver selects the backend for the duplicate test (RFC 7352):
	//   file   - per-user file in the home dir (default; cross-pod on shared storage)
	//   memory - per-process, single-pod only
	//   redis  - the sieve_duplicate dict (cross-pod)
	DuplicateDriver string `koanf:"sieve_duplicate_driver"`
	// DuplicateFile is the name of the home-dir file for DuplicateDriver "file".
	// Default: ".yarilo.sieve-duplicate".
	DuplicateFile string `koanf:"sieve_duplicate_file"`
	// VacationEnabled permits the vacation extension (RFC 5230). Default: true.
	VacationEnabled bool `koanf:"sieve_vacation_enabled"`
	// VacationMinPeriod, VacationMaxPeriod and VacationDefaultPeriod bound a
	// script's :days / :seconds, in seconds; 0 = no bound (RFC 5230 §4.1).
	VacationMinPeriod     int `koanf:"sieve_vacation_min_period"`
	VacationMaxPeriod     int `koanf:"sieve_vacation_max_period"`
	VacationDefaultPeriod int `koanf:"sieve_vacation_default_period"`
	// VacationDefaultSubject is the subject when the message has none and the
	// script gives none; VacationDefaultSubjectTemplate builds it from %{subject}.
	VacationDefaultSubject         string `koanf:"sieve_vacation_default_subject"`
	VacationDefaultSubjectTemplate string `koanf:"sieve_vacation_default_subject_template"`
	// VacationUseOriginalRecipient also takes the LMTP ORCPT as the user's address.
	VacationUseOriginalRecipient bool `koanf:"sieve_vacation_use_original_recipient"`
	// VacationCheckRecipient replies only to mail naming the user in To/Cc/Bcc (RFC 5230 §4.5).
	VacationCheckRecipient bool `koanf:"sieve_vacation_check_recipient"`
	// VacationSendFromRecipient sends the reply from the recipient instead of <>.
	VacationSendFromRecipient bool `koanf:"sieve_vacation_send_from_recipient"`
	// VacationToHeaderIgnoreEnvelope takes the reply's To from the headers alone.
	VacationToHeaderIgnoreEnvelope bool `koanf:"sieve_vacation_to_header_ignore_envelope"`

	// SubmissionHost is the upstream MTA address (host[:port]) used to send
	// outbound mail for Sieve redirect and vacation actions. Default port 25.
	// Empty string disables outbound sending (redirect/vacation are silently dropped).
	SubmissionHost string `koanf:"sieve_submission_host"`
	// SubmissionSSL controls transport security: no | smtps | starttls. Default: no.
	SubmissionSSL string `koanf:"sieve_submission_ssl"`
	// SubmissionSSLVerify checks the MTA's certificate and name. Default: true.
	SubmissionSSLVerify bool `koanf:"sieve_submission_ssl_verify"`
	// SubmissionSSLCA is a PEM file the MTA is verified against; empty = system roots.
	SubmissionSSLCA string `koanf:"sieve_submission_ssl_ca"`
	// SubmissionTimeout is the connect and command timeout in seconds. Default: 30.
	SubmissionTimeout int `koanf:"sieve_submission_timeout"`
	// SubmissionAuthSecret names the Kubernetes Secret with SMTP AUTH
	// credentials (keys: user, password), mounted by the chart as
	// YARILO_SIEVE_SUBMISSION_USER/PASSWORD env vars. Empty = no auth.
	SubmissionAuthSecret string `koanf:"sieve_submission_auth_secret" secret:"true"`

	// DefaultName is the reserved name of the per-user default Sieve script.
	// Default: "yarilo".
	DefaultName string `koanf:"sieve_default_name"`

	// GlobalBefore is an ordered list of .sieve file paths executed before
	// the user's active script, for every message.
	GlobalBefore []string `koanf:"sieve_global_before"`
	// GlobalAfter is the same, executed after the user's active script.
	GlobalAfter []string `koanf:"sieve_global_after"`
	// Global is the directory of the scripts include :global names (RFC 6609),
	// <name>.sieve each; empty means there are none.
	Global string `koanf:"sieve_global"`

	// ImapSieveEnabled activates imapsieve (RFC 6785): Sieve scripts on IMAP
	// events (APPEND, COPY/MOVE, flag change). Per-mailbox binding is via the
	// METADATA annotation /shared/imapsieve/script, not static config.
	ImapSieveEnabled bool `koanf:"imapsieve_enabled"`
	// ImapSieveScriptDir holds the admin-managed scripts the annotation names
	// (value "<name>" → <dir>/<name>.sieve).
	ImapSieveScriptDir string `koanf:"imapsieve_script_dir"`
	// ImapSieveGlobalBefore / ImapSieveGlobalAfter are ordered .sieve paths run
	// before / after the mailbox-bound script on every imapsieve event.
	ImapSieveGlobalBefore []string `koanf:"imapsieve_global_before"`
	ImapSieveGlobalAfter  []string `koanf:"imapsieve_global_after"`

	// SieveExtensions whitelists the extensions users may require.
	// Empty = allow all; non-empty = enforced at PUTSCRIPT and delivery time.
	SieveExtensions []string `koanf:"sieve_extensions"`
	// GlobalExtensions are the extensions only the administrator's scripts may
	// use, on top of sieve_extensions; users' scripts never get them (#2290).
	GlobalExtensions []string `koanf:"sieve_global_extensions"`

	// ScriptsDriver selects the script storage backend: "fs" (default) stores
	// scripts as files in the user's home directory; "redis" uses the dict
	// instance named by ScriptsDictName.
	ScriptsDriver string `koanf:"sieve_scripts_driver"`
	// ScriptsDictName is the key in Config.Dicts that points to the dict
	// instance used when ScriptsDriver is "redis". Ignored for "fs".
	ScriptsDictName string `koanf:"sieve_scripts_dict"`

	// Environments is an operator-defined set of key-value pairs exposed to
	// Sieve scripts via the vnd.yarilo.environment extension as
	// vnd.yarilo.config.<key> items.
	Environments map[string]string `koanf:"sieve_environment"`

	// PipeBinDir is the directory where yarilo looks for executables to run
	// via the vnd.yarilo.pipe action.
	PipeBinDir string `koanf:"sieve_pipe_bin_dir"`

	// PipeSocketDir is the directory where yarilo looks for Unix sockets to
	// connect to via the vnd.yarilo.pipe action. Searched before PipeBinDir.
	PipeSocketDir string `koanf:"sieve_pipe_socket_dir"`

	// PipeExecTimeout is the maximum number of seconds a piped program may
	// run before being killed.
	PipeExecTimeout int `koanf:"sieve_pipe_exec_timeout"`

	// PipeInputEOL controls the line ending written to the program's stdin:
	// "crlf" (default, matches RFC 5322) or "lf".
	PipeInputEOL string `koanf:"sieve_pipe_input_eol"`

	// FilterBinDir is the directory where yarilo looks for executables to run
	// via the vnd.yarilo.filter action.
	FilterBinDir string `koanf:"sieve_filter_bin_dir"`

	// FilterSocketDir is the directory where yarilo looks for Unix sockets to
	// connect to via the vnd.yarilo.filter action. Searched before FilterBinDir.
	FilterSocketDir string `koanf:"sieve_filter_socket_dir"`

	// FilterExecTimeout is the maximum number of seconds a filter program may
	// run before being killed.
	FilterExecTimeout int `koanf:"sieve_filter_exec_timeout"`

	// FilterInputEOL controls the line ending written to the filter program's stdin:
	// "crlf" (default, matches RFC 5322) or "lf".
	FilterInputEOL string `koanf:"sieve_filter_input_eol"`

	// ExecuteBinDir is the directory where yarilo looks for executables to run
	// via the vnd.yarilo.execute action.
	ExecuteBinDir string `koanf:"sieve_execute_bin_dir"`

	// ExecuteSocketDir is the directory where yarilo looks for Unix sockets to
	// connect to via the vnd.yarilo.execute action. Searched before ExecuteBinDir.
	ExecuteSocketDir string `koanf:"sieve_execute_socket_dir"`

	// ExecuteExecTimeout is the maximum number of seconds an execute program may
	// run before being killed.
	ExecuteExecTimeout int `koanf:"sieve_execute_exec_timeout"`

	// ExecuteInputEOL controls the line ending written to the execute program's stdin:
	// "crlf" (default, matches RFC 5322) or "lf".
	ExecuteInputEOL string `koanf:"sieve_execute_input_eol"`

	// SpamStatusHeader names the message header carrying the spam score for the
	// spamtest / spamtestplus extensions (RFC 5235), e.g. "X-Spam-Score". Empty
	// leaves spamtest unbacked (the test reports "not scanned").
	// Corresponds to sieve_spamtest_status_header.
	SpamStatusHeader string `koanf:"sieve_spamtest_status_header"`
	// SpamMaxValue is the raw header value treated as the top of the scale; the
	// score is normalised to 1..10 (or 1..100 with :percent). Default: 10.
	SpamMaxValue float64 `koanf:"sieve_spamtest_max_value"`
	// VirusStatusHeader names the header carrying the virus verdict for the
	// virustest extension (RFC 5235). Empty leaves virustest unbacked.
	// Corresponds to sieve_virustest_status_header.
	VirusStatusHeader string `koanf:"sieve_virustest_status_header"`
	// VirusMaxValue is the raw header value treated as the top of the 1..5
	// virus scale. Default: 5.
	VirusMaxValue float64 `koanf:"sieve_virustest_max_value"`
	// ReportUserAgent is the User-Agent field written into ARF feedback reports
	// generated by the vnd.yarilo.report extension (RFC 5965). Default: "yarilo".
	ReportUserAgent string `koanf:"sieve_report_user_agent"`
}

// DictServiceConfig points a session at yarilo-dict. The session names a dict;
// the engines and their URIs live in the service's own Dicts section (#1733).
type DictServiceConfig struct {
	// DictFileLockWait: seconds a file dict's writer waits for the file's lock.
	// Unset 30.
	DictFileLockWait int `koanf:"dict_file_lock_wait"`
	// DictAddr is the host:port of yarilo-dict. Empty means the process opens
	// its own dicts, which only the dict service and the CLI do.
	DictAddr string `koanf:"dict_addr"`
	// DictListen is the address yarilo-dict serves on.
	DictListen string `koanf:"dict_listen"`
	// SocketMode and SocketGroup are the octal mode and the group name a
	// unix:/path listen address gets; empty group keeps the process's.
	SocketMode  string `koanf:"socket_mode"`
	SocketGroup string `koanf:"socket_group"`
	// DictMaxConns bounds the connections one process keeps to one named dict.
	// An iteration holds its connection to the end, so one is a queue (#1902).
	DictMaxConns int `koanf:"dict_max_conns"`
}

// Socket is the permission a unix:/path listen address gets.
func (c DictServiceConfig) Socket() sockaddr.Perm { return socketPerm(c.SocketMode, c.SocketGroup) }

// DictConfig declares one named dict instance. The Config.Dicts map key is
// the logical name features reference; Driver selects the pkg/dict driver
// (file|memory|fail|redis|sql) and Settings carries driver-specific knobs.
//
// Driver-agnostic siblings of "driver"/"settings":
//
//	expire_secs - default TTL for writes; per-op OpSettings overrides
//	username    - passed as OpSettings.Username when callers omit it
//	home_dir    - passed as OpSettings.HomeDir when callers omit it
type DictConfig struct {
	Driver     string         `koanf:"driver"`
	Settings   map[string]any `koanf:"settings" secret:"true"`
	ExpireSecs uint32         `koanf:"expire_secs"`
	Username   string         `koanf:"username"`
	HomeDir    string         `koanf:"home_dir"`
}

// NamespaceConfig declares one IMAP namespace (RFC 2342 / RFC 9051 §6.3.10).
// Multiple namespaces of the same type are concatenated in declaration order.
// Empty cfg.Namespaces defaults to
// [{ Type: "personal", Prefix: "", Separator: "/", List: true }].
type NamespaceConfig struct {
	// Type is "personal", "other" or "shared" - the NAMESPACE response slot.
	Type string `koanf:"type"`
	// Prefix is the client-visible entry point ("", "Shared/", "Public/", ...).
	// Empty string is reserved for the personal namespace.
	Prefix string `koanf:"prefix"`
	// Separator is the hierarchy delimiter; may differ per namespace.
	Separator string `koanf:"separator"`
	// List is the LIST exposure: yes, children or no; bool spellings are
	// accepted. Unset: children for an owner-templated prefix, yes otherwise.
	List string `koanf:"list"`
	// Hidden keeps the namespace out of the NAMESPACE response and nothing
	// else; what LIST shows is List's decision.
	Hidden bool `koanf:"hidden"`
	// Subscriptions: whether this namespace keeps its own subscription file.
	// Unset (nil) takes the default for the namespace kind -- see
	// KeepsSubscriptions, which is the one place that decides it.
	Subscriptions *bool `koanf:"subscriptions"`
	// Inbox marks the namespace owning "INBOX". MUST be set on exactly one
	// namespace. Reserved for NS-1b.
	Inbox bool `koanf:"inbox"`
	// Location is the storage URL for this namespace (NS-1b), templated via
	// pkg/dict/varexpand (%u, %h, %n, %d), e.g. "maildir:%h".
	//
	// The 2.4 reference writes the same fact as two keys, and both spellings
	// are accepted here: mail_driver + mail_path inside the namespace say what
	// "driver:path" says, in the shape an operator migrating a 2.4
	// configuration already has. Giving both forms for one namespace is
	// refused at startup rather than resolved by precedence.
	Location string `koanf:"location"`
	// MailDriver / MailPath are the split form of Location.
	MailDriver string `koanf:"mail_driver"`
	MailPath   string `koanf:"mail_path"`
	// MailIndexPath is where this namespace writes its indexes, the split
	// spelling of the location's INDEX= option. A shared definition directory
	// is read-only, so its indexes go under the user instead.
	MailIndexPath string `koanf:"mail_index_path"`
	// IgnoreACL bypasses ACL enforcement for this namespace even when
	// acl.enabled is true - for trusted admin/public roots.
	IgnoreACL bool `koanf:"acl_ignore"`
	// Mailboxes are created, or created and subscribed, for the user, keyed by
	// the name inside the namespace (#2005).
	Mailboxes map[string]NamespaceMailboxConfig `koanf:"mailboxes"`
}

// NamespaceMailboxConfig is one configured mailbox: auto is no, create or
// subscribe; special_use is its RFC 6154 attribute, personal namespace only.
// Autoexpunge and AutoexpungeMaxMails are the folder's expunge rules; a name
// with * or ? is a mask over the user's folders for them.
type NamespaceMailboxConfig struct {
	Auto       string `koanf:"auto"`
	SpecialUse string `koanf:"special_use"`
	// Autoexpunge: how long a message stays after it was saved, or after the
	// folder's last rename if that is later; a number of seconds or a number
	// with a unit (s, m, h, d, w or their words). Unset or 0 is off.
	Autoexpunge string `koanf:"autoexpunge"`
	// AutoexpungeMaxMails: the most messages the folder keeps, the oldest
	// going first. Unset or 0 is off.
	AutoexpungeMaxMails int `koanf:"autoexpunge_max_mails"`
}

// AutoMailboxes is the namespace's mailboxes block in the form sessions read.
func (ns NamespaceConfig) AutoMailboxes() map[string]mailbox.AutoMailbox {
	if len(ns.Mailboxes) == 0 {
		return nil
	}
	out := make(map[string]mailbox.AutoMailbox, len(ns.Mailboxes))
	for name, mb := range ns.Mailboxes {
		mode, _ := mailbox.NormalizeAuto(mb.Auto)
		// Load refused a value that does not parse.
		age, _ := ParseInterval(mb.Autoexpunge)
		out[name] = mailbox.AutoMailbox{Auto: mode, SpecialUse: strings.TrimSpace(mb.SpecialUse),
			Autoexpunge: age, AutoexpungeMaxMails: uint32(max(mb.AutoexpungeMaxMails, 0))}
	}
	return out
}

// foldNamespaceLocations turns the 2.4 split spelling (mail_driver + mail_path
// inside a namespace) into the location URL the rest of the tree reads. Both
// forms say the same thing; giving both for one namespace is refused rather
// than resolved by precedence, for the reason every alias conflict is: a
// rename must not silently pick a winner.
func foldNamespaceLocations(nss []NamespaceConfig) error {
	for i := range nss {
		ns := &nss[i]
		driver := strings.TrimSpace(ns.MailDriver)
		path := strings.TrimSpace(ns.MailPath)
		if driver == "" && path == "" {
			if strings.TrimSpace(ns.MailIndexPath) != "" && strings.TrimSpace(ns.Location) == "" {
				return fmt.Errorf("config: namespace %q sets mail_index_path and no location; the index belongs to a store this namespace does not name", ns.Prefix)
			}
			continue
		}
		if strings.TrimSpace(ns.Location) != "" {
			return fmt.Errorf("config: namespace %q sets both location and mail_driver/mail_path; they are two spellings of one setting, so keep one", ns.Prefix)
		}
		if driver == "" || path == "" {
			return fmt.Errorf("config: namespace %q sets only one of mail_driver/mail_path; the pair is what names a location", ns.Prefix)
		}
		ns.Location = driver + ":" + path
		if idx := strings.TrimSpace(ns.MailIndexPath); idx != "" {
			ns.Location += ":INDEX=" + idx
		}
	}
	return nil
}

// GeneralConfig holds shared infrastructure settings inherited by all services.
type GeneralConfig struct {
	SSL     SSLConfig     `koanf:"ssl"`
	HAProxy HAProxyConfig `koanf:"haproxy"`
	XClient XClientConfig `koanf:"xclient"`
	Limits  LimitsConfig  `koanf:"limits"`
	// StartupDialRetries is the maximum number of dial attempts when connecting
	// to external dependencies (warden, Redis) at startup. Default 3.
	StartupDialRetries int `koanf:"startup_dial_retries"`
	// RepeatErrorLogEvery is the least time, in seconds, between two log lines
	// for the same repeated error. Must be positive.
	RepeatErrorLogEvery int `koanf:"repeat_error_log_every"`
	// ShutdownTimeout bounds a process's drain of its in-flight requests on
	// shutdown, seconds. Must be positive. Default 10.
	ShutdownTimeout int `koanf:"shutdown_timeout"`
}

// SSLConfig is general.ssl: the server certificate and the TLS settings every listener
// uses unless its own section overrides them.
type SSLConfig struct {
	// Canonical spellings (2.4). The pre-beta names below are aliases.
	SSLServerCert    string `koanf:"ssl_server_cert_file"`
	SSLServerKey     string `koanf:"ssl_server_key_file"`
	SSLServerAltCert string `koanf:"ssl_server_alt_cert_file"`
	SSLServerAltKey  string `koanf:"ssl_server_alt_key_file"`
	SSLMinProtocol   string `koanf:"ssl_min_protocol"`

	TLSCertAlias       string `koanf:"tls_cert"`
	TLSKeyAlias        string `koanf:"tls_key"`
	TLSAltCertAlias    string `koanf:"tls_alt_cert"`
	TLSAltKeyAlias     string `koanf:"tls_alt_key"`
	TLSMinVersionAlias string `koanf:"tls_min_version"`
}

// HAProxyConfig is general.haproxy: who may send a PROXY header, and how long to wait for it.
type HAProxyConfig struct {
	Timeout int `koanf:"timeout"` // seconds to wait for PROXY header
	// HAProxyTrustedNetworks lists the CIDRs allowed to send a PROXY header.
	// Canonical spelling; "trusted_nets" is the pre-beta alias.
	HAProxyTrustedNetworks []string `koanf:"haproxy_trusted_networks"`
	TrustedNetsAlias       []string `koanf:"trusted_nets"`
}

// XClientConfig is the global trust list for native inbound client-IP
// forwarding (IMAP ID x-originating-ip, POP3/Submission XCLIENT). Separate
// from general.haproxy; per-listener enable is ServiceConfig.XClient.
// When both PROXY and XCLIENT are active, the PROXY header is consumed first,
// the trusted-net check runs against the PROXY-rewritten peer, and the
// XCLIENT/ID forward wins as the final client IP.
type XClientConfig struct {
	TrustedNets []string `koanf:"trusted_nets"` // CIDRs whose forwarded client IP (XCLIENT/ID) is trusted
}

// LimitsConfig is general.limits.
type LimitsConfig struct {
	MaxUserIPConnections int `koanf:"mail_max_userip_connections"` // 0 = unlimited
}

// MaxUserIPConnections is the per-user-and-IP connection limit of one
// protocol, as yarilo-warden names it: the protocol's own setting, else
// general.limits. 0 is unlimited.
func (cfg *Config) MaxUserIPConnections(protocol string) int {
	if v := cfg.Protocol.userIPOverride(protocol); v != nil {
		return *v
	}
	return cfg.General.Limits.MaxUserIPConnections
}

// UserIPProtocols are the protocols with their own connection limit.
var UserIPProtocols = []string{"imap", "pop3", "submission", "lmtp", "managesieve", "jmap"}

func (p *ProtocolConfig) userIPOverride(protocol string) *int {
	switch strings.ToLower(protocol) {
	case "imap":
		return p.IMAP.MailMaxUserIPConnections
	case "pop3":
		return p.POP3.MailMaxUserIPConnections
	case "submission":
		return p.Submission.MailMaxUserIPConnections
	case "lmtp":
		return p.LMTP.MailMaxUserIPConnections
	case "managesieve":
		return p.ManageSieve.MailMaxUserIPConnections
	case "jmap":
		return p.JMAP.MailMaxUserIPConnections
	}
	return nil
}

// ServiceConfig is per-listener configuration.
// A nil pointer in ServicesConfig means the listener is not started.
type ServiceConfig struct {
	Enabled bool `koanf:"enabled"`
	// Address is the host the listener binds. Empty leaves it to the role of
	// the process binding it: BackendHost or PublicHost.
	Address string     `koanf:"address"`
	Port    int        `koanf:"port"`
	SSLMode string     `koanf:"ssl_mode"` // no | ssl | starttls | required
	SSL     *SSLConfig `koanf:"ssl"`      // overrides general.ssl
	HAProxy bool       `koanf:"haproxy_protocol"`
	// XClient enables native inbound client-IP forwarding on this listener
	// (IMAP ID x-originating-ip, POP3/Submission XCLIENT); applied only when
	// the socket peer is inside general.xclient.trusted_nets.
	XClient bool `koanf:"xclient_protocol"`

	// AllowCleartext is the reference spelling of this listener's cleartext
	// policy; auth_allow_cleartext=false is disable_plaintext_auth=true, so the
	// pair is never aliased and both at once is refused (#1286). Unset is false.
	AllowCleartext *bool `koanf:"auth_allow_cleartext"`
	// DisablePlainAuth is the pre-beta spelling, inverted. Read by the loader
	// only -- every consumer reads CleartextAllowed().
	DisablePlainAuth *bool `koanf:"disable_plaintext_auth"`
}

// CleartextAllowed reports whether this listener permits cleartext
// authentication, resolving the two spellings in one place. Unset is
// DefaultAllowCleartext.
func (s *ServiceConfig) CleartextAllowed() bool {
	if s == nil {
		return DefaultAllowCleartext
	}
	if s.AllowCleartext != nil {
		return *s.AllowCleartext
	}
	if s.DisablePlainAuth != nil {
		return !*s.DisablePlainAuth
	}
	return DefaultAllowCleartext
}

// DefaultAllowCleartext is auth_allow_cleartext for a listener that leaves it out.
const DefaultAllowCleartext = false

// PlainAuthDisabled is the same fact in the spelling the login servers use.
func (s *ServiceConfig) PlainAuthDisabled() bool { return !s.CleartextAllowed() }

// SSLRequired is ssl_mode required: STARTTLS, and no authentication before it.
func (s *ServiceConfig) SSLRequired() bool {
	return s != nil && strings.EqualFold(s.SSLMode, "required")
}

// Active returns true if the service is configured and enabled.
func (s *ServiceConfig) Active() bool { return s != nil && s.Enabled }

// The host a services.<name> listener binds when its address is empty: a
// session backend behind a login proxy keeps to loopback, and a listener
// clients reach directly takes every interface (#2416).
const (
	BackendHost = "127.0.0.1"
	PublicHost  = ""
)

// ListenAddr is the address the listener binds for a process whose role
// host is roleHost, and where its host came from: "address" or "role".
func (s *ServiceConfig) ListenAddr(roleHost string) (addr, from string) {
	if s == nil {
		return "", ""
	}
	host, from := s.Address, "address"
	if host == "" {
		host, from = roleHost, "role"
	}
	return net.JoinHostPort(host, strconv.Itoa(s.Port)), from
}

// ServicesConfig holds per-listener configuration. Each entry is named after
// the process that reads it: the *_login entries are the login proxies', which
// alone terminate client TLS, and the bare names are the session backends',
// one plain listener each (#2415). Nil pointer = listener not started.
type ServicesConfig struct {
	IMAPLogin        *ServiceConfig `koanf:"imap_login"`        // yarilo-imap-login, 143 STARTTLS
	IMAPSLogin       *ServiceConfig `koanf:"imaps_login"`       // yarilo-imap-login, 993 implicit TLS
	POP3Login        *ServiceConfig `koanf:"pop3_login"`        // yarilo-pop3-login, 110 STARTTLS
	POP3SLogin       *ServiceConfig `koanf:"pop3s_login"`       // yarilo-pop3-login, 995 implicit TLS
	SubmissionLogin  *ServiceConfig `koanf:"submission_login"`  // yarilo-submission-login, 587 STARTTLS
	SubmissionsLogin *ServiceConfig `koanf:"submissions_login"` // yarilo-submission-login, 465 implicit TLS
	LMTPLogin        *ServiceConfig `koanf:"lmtp_login"`        // yarilo-lmtp-login, 24
	ManageSieveLogin *ServiceConfig `koanf:"managesieve_login"` // yarilo-managesieve-login, 4190 STARTTLS
	JMAPLogin        *ServiceConfig `koanf:"jmap_login"`        // yarilo-jmap-login, 8443 HTTPS

	IMAP        *ServiceConfig `koanf:"imap"`        // yarilo-imap
	POP3        *ServiceConfig `koanf:"pop3"`        // yarilo-pop3
	Submission  *ServiceConfig `koanf:"submission"`  // yarilo-submission
	LMTP        *ServiceConfig `koanf:"lmtp"`        // yarilo-lmtp
	ManageSieve *ServiceConfig `koanf:"managesieve"` // yarilo-managesieve
	JMAP        *ServiceConfig `koanf:"jmap"`        // yarilo-jmap
}

// ServiceEntry is one services entry with its key.
type ServiceEntry struct {
	Name string
	Svc  **ServiceConfig
}

// Entries lists every services entry by key.
func (s *ServicesConfig) Entries() []ServiceEntry {
	return []ServiceEntry{
		{"imap_login", &s.IMAPLogin}, {"imaps_login", &s.IMAPSLogin},
		{"pop3_login", &s.POP3Login}, {"pop3s_login", &s.POP3SLogin},
		{"submission_login", &s.SubmissionLogin}, {"submissions_login", &s.SubmissionsLogin},
		{"lmtp_login", &s.LMTPLogin}, {"managesieve_login", &s.ManageSieveLogin}, {"jmap_login", &s.JMAPLogin},
		{"imap", &s.IMAP}, {"pop3", &s.POP3}, {"submission", &s.Submission},
		{"lmtp", &s.LMTP}, {"managesieve", &s.ManageSieve}, {"jmap", &s.JMAP},
	}
}

// RequireListeners refuses a start whose config lacks one of the entries this
// process reads: it reads its own keys only, never a neighbour's port.
func RequireListeners(cfg *Config, names ...string) error {
	present := map[string]bool{}
	for _, e := range cfg.Services.Entries() {
		present[e.Name] = *e.Svc != nil
	}
	var missing []string
	for _, n := range names {
		if !present[n] {
			missing = append(missing, "services."+n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("config: %s missing; this process listens only on its own entries", strings.Join(missing, ", "))
	}
	return nil
}

// ProtocolConfig holds protocol-level behaviour settings, independent of listener.
type ProtocolConfig struct {
	IMAP        IMAPProtocolConfig        `koanf:"imap"`
	POP3        POP3ProtocolConfig        `koanf:"pop3"`
	Submission  SubmissionProtocolConfig  `koanf:"submission"`
	LMTP        LMTPProtocolConfig        `koanf:"lmtp"`
	ManageSieve ManageSieveProtocolConfig `koanf:"managesieve"`
	JMAP        JMAPProtocolConfig        `koanf:"jmap"`
}

// JMAPProtocolConfig holds JMAP behaviour that is not tied to a listener. The
// limits are published in the session resource as well as enforced, since
// clients batch against them (RFC 8620 §2).
type JMAPProtocolConfig struct {
	// LockTTL: seconds of lease of the upload store and EmailSubmission locks;
	// a held lock renews it every third. Unset 15.
	LockTTL int `koanf:"jmap_lock_ttl"`
	// LockWait: seconds a request waits for one of them. Below LockTTL by
	// default: a request is held for a live holder, not for the lease of one
	// that died, and answers a temporary failure instead. Unset 10.
	LockWait int `koanf:"jmap_lock_wait"`
	// MailMaxUserIPConnections overrides general.limits for this protocol;
	// unset takes general's, 0 is unlimited (#2457).
	MailMaxUserIPConnections *int `koanf:"mail_max_userip_connections"`
	// CORSAllowOrigins lists the browser origins allowed to call the endpoint.
	// Empty denies every cross-origin request: an endpoint any page can call
	// with the user's credentials is an account-takeover surface. Exact match;
	// "*" is accepted but cannot carry credentials.
	CORSAllowOrigins []string `koanf:"jmap_cors_allow_origins"`
	// BaseURL is the public origin clients reach this deployment on. It prefixes
	// every URL in the session resource, so it must be the externally visible
	// name rather than the pod address.
	BaseURL string `koanf:"jmap_base_url"`
	// MaxConcurrentRequests caps one user's API requests in progress, and
	// separately their uploads. Default 10.
	MaxConcurrentRequests int `koanf:"jmap_max_concurrent_requests"`
	// MaxObjectsInGet caps objects per Foo/get. Default 500.
	MaxObjectsInGet int `koanf:"jmap_max_objects_in_get"`
	// MaxObjectsInSet caps objects per Foo/set. Default 500.
	MaxObjectsInSet int `koanf:"jmap_max_objects_in_set"`
	// MaxCallsInRequest caps method calls in one batch. Default 16.
	MaxCallsInRequest int `koanf:"jmap_max_calls_in_request"`
	// MaxSizeUpload caps a single blob upload. Accepts a human size (40M).
	MaxSizeUploadRaw string `koanf:"jmap_max_size_upload"`
	MaxSizeUpload    int64  `koanf:"-"`
	// MaxSizeRequest caps one API request body. Accepts a human size (10M). The
	// login layer enforces it at the edge, so an oversized body is refused
	// before it is proxied.
	MaxSizeRequestRaw string `koanf:"jmap_max_size_request"`
	MaxSizeRequest    int64  `koanf:"-"`
	// MaxBodyValueBytes is the server's ceiling on one returned body value.
	// A client's own maxBodyValueBytes (RFC 8621 §4.2.2) wins when smaller; a
	// client naming none gets this rather than the whole body, since the
	// ceiling is the operator's bound on work. Accepts a human size (256K).
	MaxBodyValueBytesRaw string `koanf:"jmap_max_body_value_bytes"`
	MaxBodyValueBytes    int64  `koanf:"-"`
	// QueryMaxLimit caps how many ids one Foo/query returns. A client's own
	// limit wins when smaller; a client naming none gets this rather than the
	// whole result set, and the response reports the limit that was applied
	// (RFC 8620 §5.5). Default 256.
	QueryMaxLimit int `koanf:"jmap_query_max_limit"`
	// MaxQueryFolders caps how many folders one Email/query may search with
	// full text. It is a bound on what a single request may take, which is a
	// different budget from fts_max_conns (what one process may take from the
	// service): a query exceeding it is refused with invalidArguments naming
	// both numbers, never answered from a truncated fan-out. Counts only the
	// folders a full-text condition would search. Default 64.
	MaxQueryFolders int `koanf:"jmap_max_query_folders"`
	// SnippetMaxChars bounds the preview a SearchSnippet carries, in visible
	// characters -- markup and escapes are not counted, or the limit would
	// shrink with every ampersand in the message. The subject is not cut.
	// Default 256, the same as the Email preview.
	SnippetMaxChars int `koanf:"jmap_snippet_max_chars"`
	// UploadTTL is how long an uploaded blob lives, in seconds. Default 3600.
	UploadTTL int `koanf:"jmap_upload_ttl"`
	// SubmissionTTLSeconds keeps an EmailSubmission record this long after
	// sending; 0 keeps none. Default 86400.
	SubmissionTTLSeconds int `koanf:"jmap_submission_ttl_seconds"`
	// PushPoll is how often a push stream's states are recomputed, in seconds,
	// for events lost while the lock service was out of reach; 0 turns push
	// off. Default 60.
	PushPoll int `koanf:"jmap_push_poll"`
	// SessionSurvival switches jmap-login's request retry and push
	// reconnect; false works as before them, whatever the windows say.
	SessionSurvival SessionSurvival `koanf:"session_survival"`
	// WebSocketTimeout closes a WebSocket that answers nothing, a ping
	// included, for this many seconds; 0 turns WebSocket off. Default 1800.
	WebSocketTimeout int `koanf:"jmap_websocket_timeout"`
	// WebSocketTicketTTL is how long a WebSocket ticket from
	// jmap_login_service is valid, in seconds; 0 issues none. Default 60.
	WebSocketTicketTTL int `koanf:"jmap_websocket_ticket_ttl"`
	// LimitRetryAfter is the Retry-After jmap-login sends with a 429 for
	// a reached connection limit, in seconds; 0 sends none. Default 10.
	LimitRetryAfter int `koanf:"jmap_limit_retry_after"`
}

// LMTPProtocolConfig is protocol.lmtp.
type LMTPProtocolConfig struct {
	// MailMaxUserIPConnections overrides general.limits for this protocol;
	// unset takes general's, 0 is unlimited (#2457).
	MailMaxUserIPConnections *int `koanf:"mail_max_userip_connections"`
	// Greeting shown in the 220 banner. Default: "Yarilo ready."
	LoginGreeting string `koanf:"login_greeting"`
	// UserdbLookupTimeout bounds, in seconds, a recipient's userdb lookup;
	// RateCounterTimeout a call to the delivery rate counter.
	UserdbLookupTimeout int `koanf:"userdb_lookup_timeout"`
	RateCounterTimeout  int `koanf:"rate_counter_timeout"`
	// AddReceivedHeader prepends a Received: header to delivered messages. Default: true.
	AddReceivedHeader bool `koanf:"lmtp_add_received_header"`
	// AddMessageID synthesises a Message-ID for a message that arrives without
	// one. Default: true.
	//
	// A message stored without one is a message nothing can reply to and
	// nothing can thread: it becomes its own root in the conversation sidecar,
	// no later reply can name it, and JMAP reports messageId as null. That is
	// permanent -- the header is part of the stored bytes, so it cannot be
	// added afterwards without rewriting mail.
	//
	// The default is true because the two deployments differ in what they can
	// lose. Behind an MTA the header is already present and this changes
	// nothing; fed LMTP directly it is the only place the identity can still be
	// given. false exists for an operator who wants the bytes untouched.
	//
	// An existing Message-ID is never rewritten, not even a malformed one:
	// whatever a sender wrote is what a reply will quote back in References.
	AddMessageID bool `koanf:"lmtp_add_message_id"`
	// SaveToDetailMailbox delivers user+folder@domain to mailbox 'folder' instead of INBOX. Default: false.
	SaveToDetailMailbox bool `koanf:"lmtp_save_to_detail_mailbox"`
	// LDAMailboxAutocreate makes a missing folder a delivery names; off, the
	// message goes to INBOX. A configured auto mailbox is made either way.
	LDAMailboxAutocreate bool `koanf:"lda_mailbox_autocreate"`
	// LDAMailboxAutosubscribe subscribes what LDAMailboxAutocreate makes.
	LDAMailboxAutosubscribe bool `koanf:"lda_mailbox_autosubscribe"`
	// QuotaFullTempfail answers a full mailbox 452 4.2.2 (retry) instead of
	// 552 5.2.2 (bounce). Default: false.
	QuotaFullTempfail bool `koanf:"quota_full_tempfail"`
	// HdrDeliveryAddress controls the Delivered-To header: none | final | original. Default: "final".
	HdrDeliveryAddress string `koanf:"lmtp_hdr_delivery_address"`
	// VerboseReplies includes diagnostic details in error responses. Default: false.
	VerboseReplies bool `koanf:"lmtp_verbose_replies"`
	// UserConcurrencyLimit is the max concurrent deliveries per user enforced
	// cluster-wide via yarilo-warden at RCPT TO. Default: 10.
	// Value 0 is a hard configuration error - operators that genuinely want
	// no limit MUST set -1 ("unlimited"), so a missing or zeroed config can
	// never silently turn off the DoS guard.
	UserConcurrencyLimit int `koanf:"lmtp_user_concurrency_limit"`
	// MaxRecipients caps RCPTs per transaction, advertised as LIMITS RCPTMAX;
	// past it 452 4.5.3. 0 = unlimited.
	MaxRecipients int `koanf:"lmtp_max_recipients"`
	// ReadTimeout is the per-command read timeout in seconds. Default: 300.
	ReadTimeout int `koanf:"read_timeout"`
	// WriteTimeout is the per-command write timeout in seconds. Default: 300.
	WriteTimeout int `koanf:"write_timeout"`
	// ClientWorkarounds is a list of client compatibility workarounds.
	ClientWorkarounds []string `koanf:"lmtp_client_workarounds"`
	// Proxy configures LMTP proxy mode (director → backend routing).
	Proxy LMTPProxyConfig `koanf:"proxy"`
	// RateLimit caps deliveries per (sender IP, recipient mailbox) pair
	// within a sliding window.
	RateLimit LMTPRateLimitConfig `koanf:"rate_limit"`
	// Pre-beta spellings, accepted as aliases and removed after beta.
	AddReceivedHeaderAlias    bool     `koanf:"add_received_header"`
	SaveToDetailMailboxAlias  bool     `koanf:"save_to_detail_mailbox"`
	HdrDeliveryAddressAlias   string   `koanf:"hdr_delivery_address"`
	VerboseRepliesAlias       bool     `koanf:"verbose_replies"`
	UserConcurrencyLimitAlias int      `koanf:"user_concurrency_limit"`
	ClientWorkaroundsAlias    []string `koanf:"client_workarounds"`
}

// LMTPRateLimitConfig configures the per-(IP, mailbox) limit enforced at
// RCPT TO. Counters live in yarilo-locks, so the limit is cluster-wide.
type LMTPRateLimitConfig struct {
	// Enabled gates the entire check. Default: true.
	Enabled bool `koanf:"rate_limit_enabled"`
	// PerRecipientBurst is the max deliveries per (sender IP, recipient
	// mailbox) pair inside one window; excess gets 451 4.7.0. Default: 100.
	PerRecipientBurst int `koanf:"rate_limit_per_recipient_burst"`
	// PerRecipientWindowSeconds is the sliding window width. Default: 60.
	PerRecipientWindowSeconds int `koanf:"rate_limit_per_recipient_window_seconds"`
	// Pre-beta spellings without the section prefix, accepted as aliases and
	// removed after beta.
	EnabledAlias                   bool `koanf:"enabled"`
	PerRecipientBurstAlias         int  `koanf:"per_recipient_burst"`
	PerRecipientWindowSecondsAlias int  `koanf:"per_recipient_window_seconds"`
}

// LMTPProxyConfig is read by yarilo-lmtp-login, which delivers each recipient
// to the backend the director's LOOKUP names; the backend ignores it.
type LMTPProxyConfig struct {
	// ProxyTimeout caps lmtp-login's backend dial and transaction, in seconds. Default: 125.
	ProxyTimeout int `koanf:"lmtp_proxy_timeout"`
	// Pre-beta spelling without the section prefix, removed after beta.
	TimeoutAlias int `koanf:"timeout"`
}

// protocol.imap.compress_memory_guard values.
const (
	CompressMemoryGuardAuto     = "auto"
	CompressMemoryGuardDisabled = "disabled"
)

// IMAPProtocolConfig is protocol.imap.
type IMAPProtocolConfig struct {
	// MailMaxUserIPConnections overrides general.limits for this protocol;
	// unset takes general's, 0 is unlimited (#2457).
	MailMaxUserIPConnections *int `koanf:"mail_max_userip_connections"`
	IdleNotifyInterval       int  `koanf:"imap_idle_notify_interval"` // seconds; 0 = disabled
	MaxLineLength            int  `koanf:"imap_max_line_length"`      // bytes; 0 = unlimited
	// SessionSurvival switches IMAP session survival as a whole; false works
	// as before it, whatever login.backend_resume_window says.
	SessionSurvival SessionSurvival `koanf:"session_survival"`
	// ResumeStateMaxSize bounds, in bytes, the session state a backend sends
	// a login pod to resume the session elsewhere; a larger state makes the
	// session not resumable until it is smaller again.
	ResumeStateMaxSize int `koanf:"imap_resume_state_max_size"`
	// SharedACLLookupTimeout bounds, in seconds, the lookup of who may see a
	// shared folder.
	SharedACLLookupTimeout int    `koanf:"shared_acl_lookup_timeout"`
	IDSend                 string `koanf:"imap_id_send"` // ID pairs; * = default; empty = disabled
	// IDRetain keeps what a client says in ID before login and hands it to the
	// auth service as client_id, which the policy server sees as device_id.
	IDRetain          bool     `koanf:"imap_id_retain"`
	LoginGreeting     string   `koanf:"login_greeting"`
	LogoutFormat      string   `koanf:"imap_logout_format"`
	ClientWorkarounds []string `koanf:"imap_client_workarounds"`
	// IMAPQuota toggles the IMAP QUOTA extension (RFC 9208). Independent of
	// the quota engine (enforcement). Default on.
	IMAPQuota bool `koanf:"imap_quota"`
	// CompressDeflate offers COMPRESS=DEFLATE (RFC 4978): the backend
	// advertises it and parses the command, the login pod compresses. The
	// client chooses whether to use it. Default on.
	CompressDeflate bool `koanf:"compress_deflate"`
	// CompressMemoryGuard is auto or disabled. auto: the login pod answers
	// COMPRESS with NO [LIMIT] while the memory the Go runtime holds is above
	// a share of its memory limit; the session goes on uncompressed.
	CompressMemoryGuard string `koanf:"compress_memory_guard"`
	// IMAPMetadata offers METADATA (RFC 5464) to IMAP clients. Off, a client
	// is not told of it and its GETMETADATA and SETMETADATA reach
	// /private/specialuse only; the store stays for the server's own uses.
	IMAPMetadata bool `koanf:"imap_metadata"`
	// IMAPMetadataNetworks, when not empty, limits IMAPMetadata to clients
	// whose address is in one of these CIDRs or addresses.
	IMAPMetadataNetworks []string `koanf:"imap_metadata_networks"`
	// SpecialUseDefaults maps a folder name (case-sensitive) to its RFC 6154
	// special-use attribute. Per-user CREATE (USE ...) overrides win via the
	// on-disk special_use file.
	SpecialUseDefaults map[string]string `koanf:"imap_special_use_defaults"`
	// Pre-beta spelling, accepted as an alias and removed after beta.
	ClientWorkaroundsAlias []string `koanf:"client_workarounds"`
}

// ACLConfig groups RFC 4314 ACL knobs.
type ACLConfig struct {
	Enabled bool `koanf:"enabled"`
	// DefaultsFromInbox makes root-level default ACLs resolve from INBOX's
	// ACL for private/shared namespaces (maildir: the namespace root is
	// INBOX, so the folder-"" default is unavailable).
	DefaultsFromInbox bool `koanf:"defaults_from_inbox"`
	// GlobalsOnly ignores per-mailbox yarilo-acl files and evaluates only the
	// global rules below.
	GlobalsOnly      bool `koanf:"acl_globals_only"`
	GlobalsOnlyAlias bool `koanf:"globals_only"`
	// Global holds operator ACL rules applied across all users, merged with
	// the per-mailbox ACL (global takes precedence).
	Global []GlobalACLRule `koanf:"global"`
	// CacheTTL is how long (seconds) a parsed per-mailbox ACL is trusted
	// before mtime+size re-validation. Default 30; 0 disables caching.
	CacheTTL int `koanf:"acl_cache_ttl"`
	// SharedDict names the dict (from the dicts section) that keeps the
	// owner registry: who granted what to whom in owner-templated
	// namespaces, which is what lets LIST user/* enumerate the owners the
	// caller may see. Empty disables the registry -- user/* then lists
	// nobody, and grants are discoverable only by naming the owner.
	SharedDict      string `koanf:"acl_sharing_map"`
	SharedDictAlias string `koanf:"acl_shared_dict"`
}

// GlobalACLRule is one global ACL entry-set scoped to a mailbox name (or the
// "*" wildcard for every mailbox).
type GlobalACLRule struct {
	// Mailbox is the mailbox name this rule applies to, or "*" for all.
	Mailbox string `koanf:"mailbox"`
	// Entries are the (identifier, rights) grants; a leading "-" on rights
	// marks a negative-rights entry.
	Entries []GlobalACLEntry `koanf:"entries"`
}

// GlobalACLEntry is one identifier→rights grant within a GlobalACLRule.
type GlobalACLEntry struct {
	Identifier string `koanf:"identifier"`
	Rights     string `koanf:"rights"`
}

// POP3ProtocolConfig is protocol.pop3.
type POP3ProtocolConfig struct {
	// MailMaxUserIPConnections overrides general.limits for this protocol;
	// unset takes general's, 0 is unlimited (#2457).
	MailMaxUserIPConnections *int   `koanf:"mail_max_userip_connections"`
	NoFlagUpdates            bool   `koanf:"pop3_no_flag_updates"`
	ReuseXUIDL               bool   `koanf:"pop3_reuse_xuidl"`
	UIDLFormat               string `koanf:"pop3_uidl_format"`
	UIDLDuplicates           string `koanf:"pop3_uidl_duplicates"` // allow | rename
	EnableLast               bool   `koanf:"pop3_enable_last"`
	DeleteType               string `koanf:"pop3_delete_type"` // expunge | flag
	DeletedFlag              string `koanf:"pop3_deleted_flag"`
	SaveUIDL                 bool   `koanf:"pop3_save_uidl"`    // persist computed UIDLs to index
	LockSession              bool   `koanf:"pop3_lock_session"` // dotlock file to prevent IMAP+POP3 conflicts
	// SessionSurvival switches POP3 session survival as a whole; false works
	// as before it: no resume ticket, a broken backend leg ends the session.
	SessionSurvival SessionSurvival `koanf:"session_survival"`
	// ResumeStateMaxSize bounds, in bytes, the listing snapshot a backend
	// sends a login pod; a larger listing makes the session not resumable.
	ResumeStateMaxSize int `koanf:"pop3_resume_state_max_size"`
	// IdleTimeout: seconds a session waits for a command, and the age of a
	// stale session lock. At least 600 (RFC 1939 §3).
	IdleTimeout int `koanf:"pop3_idle_timeout"`
	// MaxBadCommands: bad commands after which the session ends.
	MaxBadCommands int `koanf:"pop3_max_bad_commands"`
}

// SubmissionProtocolConfig is protocol.submission.
type SubmissionProtocolConfig struct {
	// MailMaxUserIPConnections overrides general.limits for this protocol;
	// unset takes general's, 0 is unlimited (#2457).
	MailMaxUserIPConnections *int   `koanf:"mail_max_userip_connections"`
	Hostname                 string `koanf:"hostname"`
	MaxMsgSize               int64  `koanf:"-"` // resolved from MaxMsgSizeRaw at load
	MaxMsgSizeRaw            string `koanf:"submission_max_mail_size"`
	MaxLineLength            int    `koanf:"max_line_length"`
	MaxRecipients            int    `koanf:"submission_max_recipients"` // 0 = unlimited
	// ClientIdleTimeout ends, in seconds, a session silent between commands,
	// and the relay transaction it holds; WriteTimeout bounds a reply write.
	ClientIdleTimeout  int         `koanf:"client_idle_timeout"`
	WriteTimeout       int         `koanf:"write_timeout"`
	RecipientDelimiter string      `koanf:"recipient_delimiter"`
	Workarounds        []string    `koanf:"submission_client_workarounds"` // whitespace-before-path | mailbox-for-path
	AddReceivedHeader  bool        `koanf:"submission_add_received_header"`
	Relay              RelayConfig `koanf:"relay"`
	// Pre-beta spellings, accepted as aliases and removed after beta.
	MaxMsgSizeRawAlias string   `koanf:"max_message_size"`
	MaxRecipientsAlias int      `koanf:"max_recipients"`
	WorkaroundsAlias   []string `koanf:"client_workarounds"`
}

// RelayConfig holds SMTP relay settings (submission_relay_* knobs).
// Host must be non-empty to enable relaying; otherwise submission returns 451.
type RelayConfig struct {
	Host string `koanf:"submission_relay_host"`
	Port int    `koanf:"submission_relay_port"` // default 25
	User string `koanf:"submission_relay_user"` // %u is the session's user
	// MasterUser, when set, authenticates as this user acting for User.
	MasterUser string `koanf:"submission_relay_master_user"`
	Password   string `koanf:"submission_relay_password" secret:"true"` // supports ${ENV_VAR}
	SSL        string `koanf:"submission_relay_ssl"`                    // no | smtps | starttls
	SSLVerify  bool   `koanf:"submission_relay_ssl_verify"`             // default true
	// SSLCA is a PEM file the relay is verified against; empty = system roots.
	SSLCA          string `koanf:"submission_relay_ssl_ca"`
	Trusted        bool   `koanf:"submission_relay_trusted"`         // send XCLIENT to relay (Postfix)
	ConnectTimeout int    `koanf:"submission_relay_connect_timeout"` // seconds, default 30
	CommandTimeout int    `koanf:"submission_relay_command_timeout"` // seconds, default 300
	// Pre-beta spellings, accepted as aliases and removed after beta.
	HostAlias           string `koanf:"host"`
	PortAlias           int    `koanf:"port"`
	UserAlias           string `koanf:"user"`
	PasswordAlias       string `koanf:"password" secret:"true"`
	SSLAlias            string `koanf:"ssl"`
	SSLVerifyAlias      bool   `koanf:"ssl_verify"`
	TrustedAlias        bool   `koanf:"trusted"`
	ConnectTimeoutAlias int    `koanf:"connect_timeout"`
	CommandTimeoutAlias int    `koanf:"command_timeout"`
}

// InternalTLSConfig controls mTLS for all inter-component connections.
// When Enabled is false every component listens on plain TCP - use this
// when a service mesh (Istio, Linkerd) handles transport security instead.
type InternalTLSConfig struct {
	Enabled bool   `koanf:"enabled"`
	Cert    string `koanf:"cert"`
	Key     string `koanf:"key"`
	CA      string `koanf:"ca"`
	// ServerName is the TLS name every internal client dial pins. Internal
	// services are reached by short name, FQDN or pod IP, so the shared
	// internal cert carries one stable SAN instead. Exception: the director
	// ring dial uses director_service.ring_tls_server_name. Empty with
	// internal_tls enabled fails loudly at startup; the chart defaults it
	// to <release>-internal.
	ServerName string `koanf:"server_name"`
	// SessionCacheSize is the TLS 1.3 client session-resumption cache size
	// (entries) for internal dials. Unset 64; 0 disables resumption.
	SessionCacheSize int `koanf:"session_cache_size"`
	// SessionCacheTTL bounds how long (seconds) a cached session may be
	// resumed, on top of LRU eviction; 0 = LRU-only. A TTL stops a cert
	// rotation from resuming stale sessions.
	SessionCacheTTL int `koanf:"session_cache_ttl"`
}

// QuotaConfig toggles the quota engine: enforcement on every save, summed
// from the index count backend. Independent of the IMAP QUOTA extension
// (protocol.imap.imap_quota), which only exposes GETQUOTA.
type QuotaConfig struct {
	Enabled bool `koanf:"enabled"`
	// Name is the quota-root name surfaced to clients: IMAP GETQUOTA and the
	// JMAP Quota objects. Empty falls back to "User quota".
	Name string `koanf:"quota_name"`
	// ExceededMessage is the text returned when a save is rejected for being
	// over quota (IMAP OVERQUOTA, LMTP 452, quota-status). Empty uses a default.
	ExceededMessage string `koanf:"quota_exceeded_message"`
	// MailSize rejects any single message larger than this (human size, e.g.
	// "50M"). Empty / "0" = unlimited. Independent of the usage limit.
	MailSize string `koanf:"quota_mail_size"`

	// StoragePercentage scales the resolved storage limit (limit*pct/100).
	// Default 100 (no scaling). Must be > 0.
	StoragePercentage int `koanf:"quota_storage_percentage"`
	// MessagePercentage scales the resolved message-count limit. Default 100.
	MessagePercentage int `koanf:"quota_message_percentage"`
	// StorageExtra is byte headroom added to the storage limit after the
	// percentage scaling (human size). Empty / "0" = none.
	StorageExtra string `koanf:"quota_storage_extra"`
	// Grace is the storage overshoot allowed past the limit on inbound delivery
	// (LMTP/LDA) only - never interactive IMAP: a size, or a percentage of the
	// effective limit from 1 to 100 ("10%"). Default "10M".
	// Canonical spelling; "quota_grace" is the pre-beta alias. The value is a
	// size, so both spellings must reach the same resolve() branch -- an alias
	// adopted after the sizes were resolved would leave the canonical field
	// parsed from nothing.
	Grace      string `koanf:"quota_storage_grace"`
	GraceAlias string `koanf:"quota_grace"`
	// IgnoreUnlimited omits the quota root from IMAP GETQUOTA/GETQUOTAROOT for a
	// user whose limits are all unlimited.
	IgnoreUnlimited bool `koanf:"quota_ignore_unlimited"`
	// MailboxCount caps the number of mailboxes (folders) a user may have.
	// 0 = unlimited. Enforced at folder creation.
	MailboxCount int64 `koanf:"quota_mailbox_count"`
	// MailboxMessageCount caps the number of messages in a single mailbox.
	// 0 = unlimited. Enforced on save.
	MailboxMessageCount int64 `koanf:"quota_mailbox_message_count"`
	// Hidden omits the quota root from IMAP GETQUOTA/GETQUOTAROOT for every user
	// (enforcement still applies).
	Hidden bool `koanf:"quota_hidden"`
	// WarningBinDir is the directory holding quota_warning execute programs.
	// Empty disables program execution (warnings then only log).
	WarningBinDir string `koanf:"quota_warning_bin_dir"`
	// WarningExecTimeout bounds a warning program's runtime in seconds. Default 10.
	WarningExecTimeout int `koanf:"quota_warning_exec_timeout"`
	// Warnings are the quota_warning rules.
	Warnings []QuotaWarning `koanf:"quota_warnings"`
	// CloneDicts names the dicts (top-level dicts: map) that mirror the
	// authoritative usage; writes fan out to all of them. The mirror is
	// advisory, never the source of truth. Empty disables cloning.
	CloneDicts []string `koanf:"quota_clone_dicts"`
	// CloneFlushDelay debounces clone writes: at most one mirror write per this
	// many seconds per session, plus a final flush on session close. Default 10.
	CloneFlushDelay int `koanf:"quota_clone_flush_delay"`
	// OverStatusMask is the wildcard the userdb quota_over_flag is matched
	// against to decide the flagged over state. Empty disables the check.
	OverStatusMask string `koanf:"quota_over_status_mask"`
	// OverStatusLazyCheck defers the over-status check from login to the first
	// quota operation.
	OverStatusLazyCheck bool `koanf:"quota_over_status_lazy_check"`
	// OverStatusExecute is the program (+ args) run from quota_warning_bin_dir
	// when the actual over-quota state diverges from the userdb flag.
	OverStatusExecute string `koanf:"quota_over_status_execute"`
}

// QuotaWarning is one quota_warning rule (fires an action when usage crosses a
// percentage of the resource limit).
type QuotaWarning struct {
	Name       string `koanf:"quota_warning_name"`
	Resource   string `koanf:"quota_warning_resource"`   // storage | message
	Threshold  string `koanf:"quota_warning_threshold"`  // over | under
	Percentage int    `koanf:"quota_warning_percentage"` // % of the limit
	Execute    string `koanf:"quota_warning_execute"`    // program (+ args) in the bin dir
}

// QuotaPolicy builds the runtime quota.Policy from the config, parsing sizes
// and applying percentage defaults.
func (q QuotaConfig) QuotaPolicy() quota.Policy {
	// A value the loader refused never reaches here.
	graceBytes, gracePercent, _ := quota.ParseGrace(q.Grace)
	return quota.Policy{
		StoragePercentage:   q.StoragePercentage,
		MessagePercentage:   q.MessagePercentage,
		StorageExtra:        quota.ParseSize(q.StorageExtra),
		StorageGrace:        graceBytes,
		StorageGracePercent: gracePercent,
		IgnoreUnlimited:     q.IgnoreUnlimited,
		MailboxCount:        q.MailboxCount,
		MailboxMessageCount: q.MailboxMessageCount,
		Hidden:              q.Hidden,
		Warnings:            q.quotaWarnings(),
		OverStatus: quota.OverStatusPolicy{
			Mask:      q.OverStatusMask,
			LazyCheck: q.OverStatusLazyCheck,
			Execute:   q.OverStatusExecute,
		},
	}
}

func (q QuotaConfig) quotaWarnings() []quota.Warning {
	if len(q.Warnings) == 0 {
		return nil
	}
	out := make([]quota.Warning, len(q.Warnings))
	for i, w := range q.Warnings {
		out[i] = quota.Warning{
			Name:       w.Name,
			Resource:   w.Resource,
			Threshold:  w.Threshold,
			Percentage: w.Percentage,
			Execute:    w.Execute,
		}
	}
	return out
}

// QuotaStatusConfig configures the yarilo-quota-status Postfix policy service.
type QuotaStatusConfig struct {
	// Listen is the TCP address the policy service binds to.
	// Postfix connects here via check_policy_service.
	// Default: "127.0.0.1:12340"
	Listen string `koanf:"listen"`
	// RecipientDelimiter is the address detail separator used to derive the
	// target folder (alice+Spam@ → Spam). Default "+".
	RecipientDelimiter string `koanf:"recipient_delimiter"`
	// Nouser is the policy action returned when the recipient is unknown in
	// userdb. Default "REJECT Unknown user"; empty falls back to DUNNO.
	Nouser string `koanf:"quota_status_nouser"`
	// Success, Toolarge and Overquota are the actions for a recipient that
	// fits, a message larger than allowed, and a full mailbox; %{error} is the reason.
	Success   string `koanf:"quota_status_success"`
	Toolarge  string `koanf:"quota_status_toolarge"`
	Overquota string `koanf:"quota_status_overquota"`
	// DefaultQuotaRules apply when the recipient's userdb entry carries no
	// quota_rule; same format, e.g. ["*:storage=5G", "Trash:storage=+1G"].
	DefaultQuotaRules []string `koanf:"default_quota_rules"`
	// AliasDict is the name of a dict defined in the top-level dicts: map
	// that resolves virtual aliases. The dict key is the recipient address
	// and the returned value is the destination address. Empty = disabled.
	//
	// Example SQL dict query for virtual + catch-all:
	//   SELECT destination FROM virtual_aliases
	//   WHERE source = '%k'
	//      OR source = CONCAT('@', SUBSTRING_INDEX('%k','@',-1))
	//   ORDER BY LENGTH(source) DESC LIMIT 1
	AliasDict string `koanf:"alias_dict"`
	// AliasMaxHops limits alias chain depth to prevent infinite loops.
	// Default: 5
	AliasMaxHops int `koanf:"alias_max_hops"`
	// AuthMasterAddr is the auth master listener each recipient is looked up on;
	// empty accepts every recipient, so the chart defaults it (#2160).
	AuthMasterAddr string `koanf:"auth_master_addr"`
}

// SessionSurvival is the switch of a section that holds survival windows.
type SessionSurvival struct {
	Enabled bool `koanf:"enabled"`
}

// LoginConfig holds settings shared by every login proxy (imap/pop3/lmtp/
// submission/managesieve/sasl), independent of protocol.
type LoginConfig struct {
	// LookupHoldMax: re-LOOKUPs while a kick is confirmed; × backoff must outlast the
	// confirm grace (#858). 0 does not retry.
	LookupHoldMax int `koanf:"lookup_hold_max"`
	// LookupHoldBackoffMs is the delay (milliseconds) between LOOKUP hold
	// retries; 0 retries at once.
	LookupHoldBackoffMs int `koanf:"lookup_hold_backoff_ms"`
	// SessionSyncInterval: seconds between full session lists to the director, which
	// bounds a wrong count (#1393). 0 sends it only on (re)connect.
	SessionSyncInterval int `koanf:"session_sync_interval"`
	// SessionGracePeriod: seconds in-flight sessions are served after SIGTERM, within
	// terminationGracePeriodSeconds. 0 closes them at once.
	SessionGracePeriod int `koanf:"session_grace_period"`
	// TransientRetries: extra attempts on a transient failure. Unset 3; 0 fails on the first.
	TransientRetries int `koanf:"transient_retries"`
	// TransientRetryBackoffMs is the pause between those attempts, milliseconds.
	TransientRetryBackoffMs int `koanf:"transient_retry_backoff_ms"`
	// TransientReloginCap: tagged NO [UNAVAILABLE] answers one connection takes before
	// it is closed. Unset 3; 0 closes on the first.
	TransientReloginCap int `koanf:"transient_relogin_cap"`
	// LoginProxyTimeout bounds, in seconds, reaching a backend and bringing the
	// session up there; a userdb proxy_timeout overrides it. Must be positive.
	LoginProxyTimeout int `koanf:"login_proxy_timeout"`
	// LoginGreetingTimeout bounds, in seconds, how long a connection waits
	// for its greeting while the auth service has not answered; past it the
	// client is told the service is unavailable. Must be positive (owner,
	// 2026-12-05; #2830).
	LoginGreetingTimeout int `koanf:"login_greeting_timeout"`
	// BackendResumeWindow is how long, in seconds from the moment a broken
	// backend leg is found, the login pod tries to resume an IMAP session on
	// the backend the director names. 0 turns resume off: a break ends the
	// session.
	BackendResumeWindow int `koanf:"backend_resume_window"`
	// BackendLeaveWait bounds, in seconds from a backend-removed kick, how
	// long an IMAP session with a command other than IDLE in flight waits for
	// the quiet point; then the leg is closed and the session resumed from the
	// break (#3048). 0 waits without a bound. Below BackendResumeWindow.
	BackendLeaveWait int `koanf:"backend_leave_wait"`
	// BackendUserTimeout bounds, in seconds, how long data to a backend may
	// stay unacknowledged (TCP_USER_TIMEOUT where the system has it) and paces
	// keepalive on an idle leg, so a node gone without a FIN is found. 0
	// leaves the kernel's own.
	BackendUserTimeout int `koanf:"backend_user_timeout"`
	// ResumeHeldCommands is how many commands a client may send while its
	// session waits for a resume; one more ends the session. Must be positive.
	ResumeHeldCommands int `koanf:"resume_held_commands"`
	// PreAuthTimeout bounds, in seconds, the time a connection may take to
	// authenticate.
	PreAuthTimeout int `koanf:"pre_auth_timeout"`
	// AuthHandshakePollMs is how often a connection waiting for the auth
	// service asks again.
	AuthHandshakePollMs int `koanf:"auth_handshake_poll_ms"`
	// ClientGoneGrace is how long, in seconds, the backend may still deliver
	// after the client left.
	ClientGoneGrace int `koanf:"client_gone_grace"`
	// DirectorLookupTimeout bounds, in seconds, one LOOKUP to the director.
	DirectorLookupTimeout int `koanf:"director_lookup_timeout"`
	// DirectorReconnectBackoffMin and Max, in seconds, pace the reconnect to
	// the director: the wait doubles from min up to max.
	DirectorReconnectBackoffMin int `koanf:"director_reconnect_backoff_min"`
	DirectorReconnectBackoffMax int `koanf:"director_reconnect_backoff_max"`
	// KickReconnectDelayMs is the pause between kick-subscriber reconnects.
	KickReconnectDelayMs int `koanf:"kick_reconnect_delay_ms"`
	// PreambleReadTimeout bounds, in seconds, a backend's read of the
	// session preamble a login pod sends.
	PreambleReadTimeout int `koanf:"preamble_read_timeout"`
	// BackendReroutes is how many times a session is routed to another
	// backend after one fails fast; 0 routes none.
	BackendReroutes int `koanf:"backend_reroutes"`
	// CompressGuardRefreshMs is how often the COMPRESS memory guard reads the
	// runtime's memory.
	CompressGuardRefreshMs int `koanf:"compress_guard_refresh_ms"`
	// CompressQuietMs is how long the backend may send nothing before the
	// compression dictionary of the reply is dropped.
	CompressQuietMs int `koanf:"compress_quiet_ms"`
	// CompressMemoryShare is the share of the memory limit above which the
	// COMPRESS memory guard refuses COMPRESS; above 0, at most 1.
	CompressMemoryShare float64 `koanf:"compress_memory_share"`
}

// SASLLoginConfig configures yarilo-sasl-login: a fronting MTA (Postfix)
// connects here and each session is proxied to yarilo-auth, keeping the
// yarilo-auth socket internal.
type SASLLoginConfig struct {
	// Listen is the TCP address Postfix's smtpd_sasl_path names; default "127.0.0.1:12345",
	// the port Postfix SASL setups commonly use.
	Listen string `koanf:"listen"`
	// AuthAddr is the yarilo-auth client-protocol address to dial.
	// Defaults to auth_service.addr when empty.
	AuthAddr string `koanf:"auth_addr"`
	// TrustedNets lists CIDR ranges allowed to connect.
	// Empty = allow all (not recommended in production).
	TrustedNets []string `koanf:"trusted_nets"`
	// HAProxy enables PROXY protocol v1/v2 header parsing.
	// When true, conn.RemoteAddr() reflects the upstream's real address.
	HAProxy bool `koanf:"haproxy_protocol"`
	// HAProxyTimeout is the read deadline for the PROXY header (seconds).
	HAProxyTimeout int `koanf:"haproxy_timeout"`
	// HAProxyNets lists CIDRs whose PROXY header is trusted.
	// Connections outside these ranges have their PROXY header ignored.
	HAProxyNets []string       `koanf:"haproxy_trusted_nets"`
	Shutdown    ShutdownConfig `koanf:"shutdown"`
}

// WardenServiceConfig configures the standalone yarilo-warden process.
type WardenServiceConfig struct {
	Listen string `koanf:"listen"`
	// Addr is the address login pods use to dial yarilo-warden.
	// Defaults to Listen when empty (single-process / dev mode).
	// In k8s set to the ClusterIP service DNS, e.g. "yarilo-warden:9101".
	Addr string `koanf:"addr"`
	// SocketMode and SocketGroup are the octal mode and the group name a
	// unix:/path listen address gets; empty group keeps the process's.
	SocketMode  string         `koanf:"socket_mode"`
	SocketGroup string         `koanf:"socket_group"`
	Shutdown    ShutdownConfig `koanf:"shutdown"`
	// FailOpen controls login-pod behaviour when yarilo-warden is unreachable.
	// true = allow the session; false (default) = reject the session.
	FailOpen bool `koanf:"fail_open"`
	// Conns: pooled connections a login pod keeps to yarilo-warden (#878). Must be positive.
	Conns int `koanf:"conns"`
	// EventQueueSize: SELECT events queued for the warden; a full queue drops the
	// oldest. Must be positive.
	EventQueueSize int `koanf:"warden_service_event_queue_size"`
	// StateBackend selects the shared-state store: "memory" (default, single
	// replica) or "redis" (survives restart, required for replicas > 1).
	StateBackend string `koanf:"state_backend"`
	// RedisAddr is the Redis URL used when StateBackend="redis".
	// Format: redis://[password@]host:port/db
	RedisAddr string `koanf:"redis_addr"`
	// RedisPassword overrides the URL's; ${ENV} keeps it out of the ConfigMap.
	RedisPassword string `koanf:"redis_password" secret:"true"`
	// SentinelAddrs and SentinelMaster find the master through Sentinel; the
	// db and password still come from RedisAddr, its host is not used (#2505).
	SentinelAddrs    []string `koanf:"sentinel_addrs"`
	SentinelMaster   string   `koanf:"sentinel_master"`
	SentinelUser     string   `koanf:"sentinel_user"`
	SentinelPassword string   `koanf:"sentinel_password" secret:"true"`
	// KeyPrefix / ChannelPrefix namespace warden's Redis keys and Pub/Sub
	// channels. Empty = defaults "yarilo:warden:" / "yarilo:warden:events:".
	KeyPrefix     string `koanf:"key_prefix"`
	ChannelPrefix string `koanf:"channel_prefix"`
	// Seconds unless named otherwise; every one must be positive.
	RedisOpTimeout    int `koanf:"redis_op_timeout"`
	RedisProbeTimeout int `koanf:"redis_probe_timeout"`
	RedisScanCount    int `koanf:"redis_scan_count"`
	SessionTTL        int `koanf:"session_ttl"`
	SweepInterval     int `koanf:"sweep_interval"`
	SubscriberOutbox  int `koanf:"subscriber_outbox"`
	ClientDialTimeout int `koanf:"client_dial_timeout"`
	ClientAttempts    int `koanf:"client_attempts"`
}

// Socket is the permission a unix:/path listen address gets.
func (c WardenServiceConfig) Socket() sockaddr.Perm { return socketPerm(c.SocketMode, c.SocketGroup) }

// ClientAddr returns the address login pods use to dial yarilo-warden.
func (c WardenServiceConfig) ClientAddr() string {
	if c.Addr != "" {
		return c.Addr
	}
	return c.Listen
}

// AuthServiceConfig configures the standalone yarilo-auth process.
// Listen is the client-protocol address; MasterListen, when non-empty, opens
// the password-less master protocol for admin tooling and userdb lookups.
// Both listeners share the global InternalTLS material.
type AuthServiceConfig struct {
	Listen string `koanf:"listen"`
	// Addr is the address login pods use to dial yarilo-auth.
	// Defaults to Listen when empty (single-process / dev mode).
	// In k8s set to the ClusterIP service DNS, e.g. "yarilo-auth:9100".
	Addr         string `koanf:"addr"`
	MasterListen string `koanf:"master_listen"`
	// MasterAddr is the address backend services use to dial the
	// yarilo-auth master protocol for userdb lookups (USER command).
	// Defaults to empty (userdb checks disabled) when not set.
	MasterAddr string `koanf:"master_addr"`
	// SocketMode and SocketGroup are the octal mode and the group name a
	// unix:/path listen gets; empty group keeps the process's. The master
	// listener answers without a password, so it has its own pair.
	SocketMode        string `koanf:"socket_mode"`
	SocketGroup       string `koanf:"socket_group"`
	MasterSocketMode  string `koanf:"master_socket_mode"`
	MasterSocketGroup string `koanf:"master_socket_group"`
	// ResumeTicketKey signs the resume tickets a login pod opens a session
	// again with when its backend goes away; every yarilo-auth replica needs
	// the same one. Empty issues none, and no session is resumed.
	ResumeTicketKey string `koanf:"resume_ticket_key" secret:"true"`
	// SASLExchangeTTL is how long, in seconds, a multi-step SASL exchange
	// waits for its next step.
	SASLExchangeTTL int `koanf:"sasl_exchange_ttl"`
	// StartupRetryDelayMs paces yarilo-auth's dial checks at start, and
	// DialCheckTimeout (seconds) bounds each.
	StartupRetryDelayMs int `koanf:"startup_retry_delay_ms"`
	DialCheckTimeout    int `koanf:"dial_check_timeout"`
	// MaxConcurrentRequests is how many requests one auth connection serves
	// at once.
	MaxConcurrentRequests int `koanf:"max_concurrent_requests"`
	// MasterSessionUsers are the users, by name or uid, whose processes may
	// issue a session on a unix:/path master listener; empty lets none.
	MasterSessionUsers []string `koanf:"master_session_users"`
	// StartupWaitSeconds bounds the wait for auth at startup only (#1369).
	// Unset 30; 0 does not wait.
	StartupWaitSeconds int            `koanf:"auth_startup_wait"`
	Shutdown           ShutdownConfig `koanf:"shutdown"`
}

// Socket is the permission a unix:/path client listen address gets.
func (c AuthServiceConfig) Socket() sockaddr.Perm { return socketPerm(c.SocketMode, c.SocketGroup) }

// MasterSocket is the permission a unix:/path master listen address gets.
func (c AuthServiceConfig) MasterSocket() sockaddr.Perm {
	return socketPerm(c.MasterSocketMode, c.MasterSocketGroup)
}

// socketPerm reads a mode validate has already accepted.
func socketPerm(mode, group string) sockaddr.Perm {
	m, _ := sockaddr.ParseMode(mode)
	return sockaddr.Perm{Mode: m, Group: group}
}

// ClientAddr returns the address login pods use to dial yarilo-auth.
func (c AuthServiceConfig) ClientAddr() string {
	if c.Addr != "" {
		return c.Addr
	}
	return c.Listen
}

// ThreadingConfig controls conversation threading: which messages a delivery
// records as belonging together.
type ThreadingConfig struct {
	// ThreadingLockTTL: seconds of lease of the account's thread lock and of its
	// merge lock; a held lock renews it every third. Unset 15.
	ThreadingLockTTL int `koanf:"threading_lock_ttl"`
	// ThreadingLockWait: seconds a save queues for the thread lock another save
	// holds before it goes on without recording its thread. Unset 2.
	ThreadingLockWait int `koanf:"threading_lock_wait"`
	// ThreadingLockTimeout: seconds of one whole thread step, the wait and the
	// work under the lock together; above ThreadingLockWait. Unset 10.
	ThreadingLockTimeout int `koanf:"threading_lock_timeout"`
	// ThreadingMergeLockWaitMs: milliseconds a save waits to merge the thread
	// log; below ThreadingLockWait. Unset 100.
	ThreadingMergeLockWaitMs int `koanf:"threading_merge_lock_wait_ms"`
	// ThreadingBackfillTimeout: seconds yarilo-migrate gives one account's
	// thread rebuild under the thread lock. Unset 1800.
	ThreadingBackfillTimeout int `koanf:"threading_backfill_timeout"`
	// ThreadingLateLockWaitMs: milliseconds a read waits for the thread lock to
	// thread what a save left out; below ThreadingLockWait. Unset 1000.
	ThreadingLateLockWaitMs int `koanf:"threading_late_lock_wait_ms"`
	// ThreadingLateMax: messages one read threads at most. Unset 64.
	ThreadingLateMax int `koanf:"threading_late_max"`
	// Enabled turns on the delivery-time write of the threading sidecar.
	//
	// On by default: the readers landed (Thread/get, Thread/changes,
	// FETCH THREADID) and the cost was measured before the default moved
	// (#1425) -- ~1ms per delivery, flat across drivers and account sizes.
	// An account with this off behaves as it did before threading existed:
	// every message its own conversation.
	Enabled bool `koanf:"threading_enabled"`
	// ThreadingCacheIdle: seconds an account's fold is kept after its last use (#1396).
	// Unset 300; 0 never caches.
	ThreadingCacheIdle int `koanf:"threading_cache_idle"`
	// ThreadingTailSize is the thread log's size past which it is merged into
	// its sorted base; unset 128 KiB, "0" never merges (#2641).
	ThreadingTailSize    int64  `koanf:"-"` // resolved from ThreadingTailSizeRaw at load
	ThreadingTailSizeRaw string `koanf:"threading_tail_size"`
	// ThreadingMaxThread is how many messages a conversation holds; the next
	// one that would join a full conversation starts a new one (#2641). Unset
	// 1000; at most MaxThreadMembers, what one stored member list holds.
	ThreadingMaxThread int `koanf:"threading_max_thread"`
}

// MaxThreadMembers is the most members one thread's stored list holds: 32
// bytes a member in a value of at most 65535 bytes.
const MaxThreadMembers = 65535 / 32

// CacheIdle reports the fold cache's idle period.
func (c ThreadingConfig) CacheIdle() time.Duration {
	return time.Duration(c.ThreadingCacheIdle) * time.Second
}

// AuthClientConfig tunes how components talk to the yarilo-auth MASTER
// listener. One section rather than a pair of knobs in every consumer: the
// pooling behaviour is a property of the client, not of whoever happens to
// call it, and the master ADDRESS is already spelled four times across
// sections (#994) without this making it worse.
type AuthClientConfig struct {
	// PoolSize: pooled master-protocol connections (#1402); Close waits PoolCloseWaitMs per busy slot.
	// Unset 4; 0 dials per lookup.
	PoolSize int `koanf:"auth_client_pool_size"`
	// PoolIdleTimeoutSecs closes a pooled connection unused this long. Unset 300; 0 never.
	PoolIdleTimeoutSecs int `koanf:"auth_client_pool_idle_timeout"`

	// How a process waits on yarilo-auth, seconds: one VERIFY or CONSUME, one
	// AUTH or other request, one connection attempt, one socket write.
	VerifyTimeout  int `koanf:"auth_client_verify_timeout"`
	RequestTimeout int `koanf:"auth_client_request_timeout"`
	// MasterLookupTimeout bounds, in seconds, the userdb lookup a backend makes
	// while it takes a session from a login pod.
	MasterLookupTimeout int `koanf:"auth_client_master_lookup_timeout"`
	DialTimeout         int `koanf:"auth_client_dial_timeout"`
	WriteTimeout        int `koanf:"auth_client_write_timeout"`
	// TCP keepalive of a connection to yarilo-auth: idle and interval in
	// seconds, and the probes before it is torn down.
	KeepAliveIdle     int `koanf:"auth_client_keepalive_idle"`
	KeepAliveInterval int `koanf:"auth_client_keepalive_interval"`
	KeepAliveCount    int `koanf:"auth_client_keepalive_count"`
	// Redial after a lost connection, and the wait for yarilo-auth at startup:
	// from the minimum, doubling, up to the maximum, milliseconds.
	ReconnectBackoffMinMs int `koanf:"auth_client_reconnect_backoff_min_ms"`
	ReconnectBackoffMaxMs int `koanf:"auth_client_reconnect_backoff_max_ms"`
	StartupBackoffMinMs   int `koanf:"auth_client_startup_backoff_min_ms"`
	StartupBackoffMaxMs   int `koanf:"auth_client_startup_backoff_max_ms"`
	// A pooled master connection idle for PoolProbeAfterSecs is probed before
	// use; it must stay below pool_idle_timeout. Closing waits PoolCloseWaitMs
	// for each slot still in use.
	PoolProbeAfterSecs int `koanf:"auth_client_pool_probe_after"`
	PoolCloseWaitMs    int `koanf:"auth_client_pool_close_wait_ms"`
}

// WelcomeConfig is the welcome message user/welcome adds to an INBOX.
type WelcomeConfig struct {
	// MessageFile is the text, RFC 5322 with %u, %n and %d; %d in the path
	// picks a domain's file, "default" standing for a domain with none. Read by
	// the backend API at each call. Empty turns the welcome off.
	MessageFile string `koanf:"welcome_message_file"`
}

// PoolIdleTimeout reports the eviction period; 0 never evicts.
func (c AuthClientConfig) PoolIdleTimeout() time.Duration {
	return time.Duration(c.PoolIdleTimeoutSecs) * time.Second
}

// LocksClientConfig configures how session processes (yarilo-imap,
// yarilo-pop3, yarilo-submission, yarilo-lmtp) connect to a yarilo-locks
// service. Empty Mode disables cross-process locking - single-process tests
// and CLI dev runs. Production k8s sets Mode=remote with one or more
// Endpoints pointing at the yarilo-locks ClusterIP Service.
type LocksClientConfig struct {
	Mode      string   `koanf:"mode"`      // remote | embedded | ""
	Endpoints []string `koanf:"endpoints"` // remote: ["yarilo-locks.svc:9104", ...]
	Socket    string   `koanf:"socket"`    // embedded: /run/yarilo/locks.sock
	// StartupWaitSeconds bounds the first wait for the lock service; 0 does
	// not wait (#1350).
	StartupWaitSeconds int `koanf:"locks_client_startup_wait"`
	// WaitPoolSize: connections for waiting acquires, sized for concurrent waiters.
	// Must be positive.
	WaitPoolSize int `koanf:"locks_client_wait_pool_size"`
	// WaitDeadlineMargin, seconds: how long past its wait limit a waiting
	// lock request keeps its connection open for the answer. Must be positive.
	WaitDeadlineMargin int `koanf:"locks_client_wait_deadline_margin"`
	// DialTimeoutSeconds: how long the first connection may take after the
	// startup wait ends. Must be positive (#3018).
	DialTimeoutSeconds int `koanf:"locks_client_dial_timeout"`
	// DefaultWait, seconds: how long a queued acquire waits when its caller
	// gives no limit and no deadline. Must be positive (#3095).
	DefaultWait int `koanf:"locks_client_default_wait"`
	// BusyBackoffMaxMs: the longest pause between tries on a lock service that
	// does not queue waiters. Must be positive (#3095).
	BusyBackoffMaxMs int `koanf:"locks_client_busy_backoff_max_ms"`
	// BusyBackoffMinMs: the first such pause, doubled per try up to the max.
	// Positive and not above locks_client_busy_backoff_max_ms (#3100).
	BusyBackoffMinMs int `koanf:"locks_client_busy_backoff_min_ms"`
}

// StartupWait is how long a process waits at startup for auth to answer; 0
// does not wait.
func (c AuthServiceConfig) StartupWait() time.Duration {
	return time.Duration(c.StartupWaitSeconds) * time.Second
}

// StartupWait is how long a process waits at startup for yarilo-locks to answer; 0
// does not wait.
func (c LocksClientConfig) StartupWait() time.Duration {
	return time.Duration(c.StartupWaitSeconds) * time.Second
}

// StartupDeadline bounds the whole first connection to yarilo-locks: the
// startup wait plus one dial after it.
func (c LocksClientConfig) StartupDeadline() time.Duration {
	return c.StartupWait() + time.Duration(c.DialTimeoutSeconds)*time.Second
}

// DialTimeout is fts_dial_timeout as a duration.
func (c FTSConfig) DialTimeout() time.Duration {
	return time.Duration(c.DialTimeoutSeconds) * time.Second
}

// FTSConfig configures full-text search: the engine selection, the
// yarilo-fts service topology and the indexing/search behaviour. The engine
// is required when enabled - startup fails fast on a missing or unknown name
// so the active engine is always stated in config. See https://doc.yarilomail.org/latest/features/fts.html.
type FTSConfig struct {
	// IndexLockTTL: seconds of lease of a user's FTS index lock in yarilo-fts;
	// a held lock renews it every third. Unset 300.
	IndexLockTTL int `koanf:"fts_index_lock_ttl"`
	// IndexLockWait: seconds an index pass waits for it before it is reported
	// busy and left to the background retry. Unset 30.
	IndexLockWait int  `koanf:"fts_index_lock_wait"`
	Enabled       bool `koanf:"enabled"`
	// Engine selects the active FTS engine: "flatcurve" (Xapian, cgo image)
	// or "bleve" (a follow-up stream). No implicit default.
	Engine string `koanf:"fts_engine"`

	// Mode / Addr / Listen follow the locks_service topology model:
	// remote = a yarilo-fts Deployment, embedded = in-process (tests/CLI).
	Mode   string `koanf:"fts_mode"`
	Addr   string `koanf:"fts_addr"`
	Listen string `koanf:"fts_listen"`
	// AuthMasterAddr is the yarilo-auth master listener for userdb lookups
	// (storage identity of the user being indexed). Empty = resolver defaults.
	AuthMasterAddr string `koanf:"fts_auth_master_addr"`
	// StorageType declares what the index shards sit on: "local" (default) or
	// "nfs". Not detected -- declared, as the reference declares mail_nfs_index
	// rather than probing: an approach that changes with the filesystem must be
	// a setting, not an inference, and not a comment (#1176).
	//
	// It decides where a durability call is real. Directory entries are the
	// case in hand: a local filesystem needs the fsync after a compaction's
	// rename and removals, while NFS commits metadata operations before the
	// reply by protocol and offers no commit-a-directory call at all, so the
	// same fsync is a no-op there. Wrong either way costs little (a wasted
	// syscall, or a rebuild through Rescan after a crash), which is why the
	// default is the one that does MORE work.
	StorageType string `koanf:"fts_storage_type"`
	// MaxConns is how many connections a session process keeps to yarilo-fts.
	// One connection serialises request/response pairs, so this is what decides
	// how many lookups actually run at once - a search fan-out over several
	// folders is queued, not parallel, until this is above one. Connections are
	// opened on demand. Default 4.
	MaxConns int `koanf:"fts_max_conns"`
	// DialTimeoutSeconds bounds one connection to yarilo-fts and the wait for
	// a free one in the pool. Must be positive (#3020).
	DialTimeoutSeconds int `koanf:"fts_dial_timeout"`
	// IndexWorkers is how many mailboxes yarilo-fts indexes at once. The engine
	// holds one mutex per user, so raising this parallelises across users, not
	// across one user's mailboxes: a second worker on the same user would wait
	// inside the engine while other users' mail stays unindexed. Dispatch
	// therefore hands each worker a different user. Default 1.
	IndexWorkers int `koanf:"fts_index_workers"`
	// PrefetchDepth is how many messages an index pass reads ahead of the one
	// it is tokenising, so storage reads overlap with parsing. Below two it
	// reads one at a time, which is the behaviour without prefetching at all.
	//
	// Default 1, i.e. off. Measured on local-ish storage, reading is 0.3% of a
	// pass and tokenising is the rest, so overlapping them buys almost nothing
	// while the read-ahead window costs memory once per worker. Raise it where
	// reads are actually slow - cold alt-tier storage, or an NFS mount whose
	// cache is not warm - where fts_read_seconds is a real share of
	// fts_build_seconds.
	PrefetchDepth int `koanf:"fts_prefetch_depth"`
	// PrefetchMaxBytes caps what those messages may hold in memory at once.
	// Depth alone is not a bound: four large attachments would sit there
	// together. Accepts a human size (32M).
	PrefetchMaxBytesRaw string `koanf:"fts_prefetch_max_bytes"`
	PrefetchMaxBytes    int64  `koanf:"-"`

	Autoindex              bool     `koanf:"fts_autoindex"`
	AutoindexMaxRecentMsgs int      `koanf:"fts_autoindex_max_recent_msgs"`
	MessageMaxSize         int64    `koanf:"-"` // resolved from MessageMaxSizeRaw at load
	MessageMaxSizeRaw      string   `koanf:"fts_message_max_size"`
	HeaderIncludes         []string `koanf:"fts_header_includes"`
	HeaderExcludes         []string `koanf:"fts_header_excludes"`
	CommitLimit            int      `koanf:"fts_commit_limit"`

	// HandleIdleTimeoutSecs: an unused index handle (and its write lock) is closed
	// after this long (#1396). 0 never closes one.
	HandleIdleTimeoutSecs int `koanf:"fts_handle_idle_timeout"`

	SearchAddMissing string `koanf:"fts_search_add_missing"`
	// SearchReadFallback falls back to the exact scan when a lookup fails or
	// the index lags. Email/query falls back only for a filter of header
	// conditions, which it answers from headers; text and body are refused.
	SearchReadFallback bool `koanf:"fts_search_read_fallback"`
	SearchTimeoutSecs  int  `koanf:"fts_search_timeout"`
	// SearchFirstIndexGraceSecs bounds the wait for a mailbox that has NOTHING
	// indexed yet. Such a mailbox gives no signal to judge the indexer by: a
	// flat checkpoint is what a job not yet picked up looks like, and what a
	// broken engine looks like. The lag heuristic that protects a client from
	// a broken engine needs movement to reason about, so on a first index this
	// grace is the bound instead, and it is separate because it measures queue
	// latency rather than indexing speed (#1379).
	SearchFirstIndexGraceSecs int  `koanf:"fts_search_first_index_grace"`
	SearchTimeoutSecsAlias    int  `koanf:"fts_search_timeout_secs"`
	SearchStrict              bool `koanf:"fts_search_strict"`
	// SearchPollIntervalMs: how often a search waiting for the index reads its
	// status. SearchStallTimeoutMs: how long a running pass may leave the
	// checkpoint flat before the search stops waiting (#3064).
	SearchPollIntervalMs int `koanf:"fts_search_poll_interval_ms"`
	SearchStallTimeoutMs int `koanf:"fts_search_stall_timeout_ms"`
	// IndexBusyRetries, IndexBusyRetryDelayMs, IndexBusyRetryMaxDelay: a pass
	// that finds its folder busy has this many attempts, the first included,
	// after the delay doubled per attempt up to the max delay (seconds).
	IndexBusyRetries       int `koanf:"fts_index_busy_retries"`
	IndexBusyRetryDelayMs  int `koanf:"fts_index_busy_retry_delay_ms"`
	IndexBusyRetryMaxDelay int `koanf:"fts_index_busy_retry_max_delay"`
	// IndexDBLockAttempts, IndexDBLockRetryDelayMs: an index write the search
	// database refuses as locked is tried this many times in all, this far apart (#3095).
	IndexDBLockAttempts     int `koanf:"fts_index_db_lock_attempts"`
	IndexDBLockRetryDelayMs int `koanf:"fts_index_db_lock_retry_delay_ms"`
	// IndexReconcileAfterMs: a folder's excess is reconciled by a pass that sees
	// it at least this long after the first sighting; 0 by the next pass (#3120).
	IndexReconcileAfterMs int `koanf:"fts_index_reconcile_after_ms"`
	// IndexWriteIdleMs: a user's index with no write for this long gives up its
	// write lock; 0 keeps it until the handle closes.
	IndexWriteIdleMs int `koanf:"fts_index_write_idle_ms"`
	// Search disables FTS SEARCH while indexing keeps running (#726 item
	// 3) - incident degradation (bad query results, engine misbehaving)
	// without losing index freshness. Sessions treat Search=false as "no
	// FTS filter" (sequential scan); autoindex/write-through indexing is
	// unaffected, since it never checks this flag.
	Search bool `koanf:"fts_search"`

	Languages       []string `koanf:"languages"`
	LanguageFilters []string `koanf:"language_filters"`
	// LanguageFiltersOverride replaces LanguageFilters for specific
	// languages (#726 item 4) - e.g. a language with no Snowball stemmer
	// (uk) shouldn't carry "snowball" in its chain even though other
	// configured languages do. A language absent from this map uses
	// LanguageFilters unchanged; a present language's list is a full
	// replacement, not a merge. Every key must also appear in Languages -
	// validated at chain construction (catches typos like "ukr").
	LanguageFiltersOverride map[string][]string `koanf:"fts_language_filters_override"`
	// Generic/address tokenizer byte caps (#726). Must be positive.
	LanguageTokenMaxLen   int `koanf:"language_tokenizer_generic_token_maxlen"`
	LanguageAddressMaxLen int `koanf:"language_tokenizer_address_token_maxlen"`
	// LanguageTokenizerAlgorithm (#726 item 2): "simple" (default, the only
	// one implemented) or "tr29" - accepted but rejected at startup with a
	// clear error until the TR29 tokenizer lands (blocked on the Bleve
	// stream). LanguageTokenizerWB5A / LanguageTokenizerExplicitPrefix are
	// TR29-only knobs, also accepted-but-rejected-if-true for the same
	// reason: a silent no-op would be worse than a clear startup error.
	LanguageTokenizerAlgorithm      string `koanf:"language_tokenizer_generic_algorithm"`
	LanguageTokenizerWB5A           bool   `koanf:"language_tokenizer_generic_wb5a"`
	LanguageTokenizerExplicitPrefix bool   `koanf:"language_tokenizer_generic_explicit_prefix"`

	// IndexRoot is where FTS data lives: a location template expanded per user
	// with ~/, %h, %u, %n and %d, like every other storage location.
	//
	// Written "posix:prefix=<path>", the fs-api form, so a value carried over
	// from an equivalent deployment needs no editing. Naming the driver says
	// the value is a filesystem path rather than a location in some store, and
	// leaves room for a store that is not one without changing what already
	// works. posix:<path> and a bare path are also read.
	//
	// Defaults to posix:prefix=%h/fts/ - outside the mail tree, which is the
	// placement the two data kinds want. Empty restores the historical behaviour of
	// keeping it inside the mail index tree (INDEX= override → mail path →
	// home).
	//
	// FTS data is derived - it can be deleted and rebuilt; mail cannot - and
	// it is write-heavy. Those are different durability and I/O requirements
	// with, until now, no way to place them accordingly.
	//
	// Changing it on a running deployment does not move anything: the old data
	// stays where it was and the index rebuilds at the new location on demand.
	// That is safe precisely because the data is derived, and it is also why
	// the old directories have to be removed by hand if the space matters.
	//
	// The default changed in 2.3.64, so an upgrade is such a change: existing
	// indexes are orphaned in the mail tree and rebuilt under %h/fts on first
	// search or autoindex. Set it to "" to keep the old placement.
	//
	// That promise covers *moving* a root, not sharing one. A template that
	// does not distinguish accounts merges their indexes, and a rebuild does
	// not unmerge what merged -- it merges it again. Hence the startup check:
	// %h, %u and ~/ separate accounts on their own, %d and %n only together
	// (#1095).
	IndexRoot string `koanf:"fts_index_root"`

	// AutoindexExclude lists mailboxes autoindexing skips: special-use flags
	// written with their backslash ("\\Junk"), or names with * and ? wildcards
	// (".EXPUNGED/*"). Empty excludes nothing.
	//
	// Junk and trash are the reason it exists: high volume, attachment-heavy,
	// almost never searched, and indexing cost is dominated by tokenisation.
	//
	// Exclusion applies to AUTOINDEXING only. An explicit rescan and the
	// catch-up a search triggers both still index the mailbox, so an excluded
	// folder is un-pre-indexed rather than unsearchable.
	//
	// A flag is resolved against imap_special_use_defaults, not the per-user
	// special-use file: reading that takes the cross-process lock, and the
	// autoindex hook runs on every delivery.
	AutoindexExclude []string `koanf:"fts_autoindex_exclude"`

	FlatcurveCommitLimit int `koanf:"fts_flatcurve_commit_limit"`
	// FlatcurveMinTermSize is the shortest term worth indexing, in CHARACTERS.
	//
	// It counted bytes until #1055, which made it a different rule per script:
	// a one-character Latin word was dropped while a one-character Cyrillic or
	// CJK one was kept, because their bytes outnumbered their characters. The
	// default of 2 now means what it was always meant to mean - drop single
	// characters - in every script rather than only in Latin.
	FlatcurveMinTermSize int `koanf:"fts_flatcurve_min_term_size"`
	// FlatcurveOptimizeLimit queues a mailbox for automatic background
	// shard compaction once its sealed-shard count reaches this value
	// (#715), in addition to the manual `yarctl fts optimize`
	// command. 0 explicitly disables auto-optimize (manual only) - this is
	// NOT defaulted at the flatcurve.Options layer, only here, so an
	// operator's explicit 0 is respected rather than silently coerced back
	// to the default.
	FlatcurveOptimizeLimit   int  `koanf:"fts_flatcurve_optimize_limit"`
	FlatcurveRotateCount     int  `koanf:"fts_flatcurve_rotate_count"`
	FlatcurveRotateTimeMsecs int  `koanf:"fts_flatcurve_rotate_time"`
	FlatcurveSubstringSearch bool `koanf:"fts_flatcurve_substring_search"`

	// FlatcurvePrefixSearch decides which search terms are expanded as
	// prefixes: "yes" (every term), "no" (none), "N" (terms of at least N
	// characters) or "N-M" (a range). Lengths are counted in characters.
	//
	// It matters because a prefix search asks the index for every term
	// beginning with what was typed, and a short one can name a large part of
	// it. Measured against a vocabulary sharing prefixes: a two-character term
	// cost 26x an exact match, a six-character one 2.2x, and an eight-character
	// one nothing at all.
	//
	// The default expands everything, which is what the engine did before the
	// setting existed. It is UNMEASURED as a default, in the sense of #1049: the
	// useful threshold depends on how the corpus distributes prefixes, not on
	// length alone, so it cannot be chosen once for every deployment. Measure
	// against a real index before narrowing it.
	//
	// Note that fts_flatcurve_substring_search stores suffixes at index time
	// and they are only reachable by prefix expansion, so "no" turns substring
	// search off in effect. That combination is refused at startup rather than
	// served quietly.
	FlatcurvePrefixSearch string `koanf:"fts_flatcurve_prefix_search"`

	// DecoderDriver selects the external attachment-text-extraction backend:
	// "none" (default - attachments stay unindexed beyond HTML/text parts),
	// "script" (a yarilo-owned line protocol over DecoderScriptAddr), or
	// "tika" (HTTP to an Apache Tika server at DecoderTikaURL). See #669.
	DecoderDriver string `koanf:"fts_decoder_driver"`
	// DecoderScriptAddr accepts "unix:///path/to.sock" (standalone/embedded,
	// a co-located decoder process) or "host:port" (k8s/backend, the decoder
	// runs as its own Deployment/Service) - mirrors pkg/locks' embedded-vs-
	// remote Dialer split, since a bare socket path doesn't fit a topology
	// where the decoder isn't co-located with yarilo-fts.
	DecoderScriptAddr string `koanf:"fts_decoder_script_addr"`
	// DecoderTikaURL is the base URL of an Apache Tika server, e.g.
	// "http://tika.yarilo-sb.svc.cluster.local:9998".
	DecoderTikaURL string `koanf:"fts_decoder_tika_url"`
	// DecoderMaxSize caps the attachment bytes sent to the decoder per part
	// (0 = unlimited). Independent of MessageMaxSize, which caps indexed text
	// AFTER decoding.
	DecoderMaxSize    int64  `koanf:"-"` // resolved from DecoderMaxSizeRaw at load
	DecoderMaxSizeRaw string `koanf:"fts_decoder_max_size"`
	// DecoderTimeoutSecs bounds a single decode call.
	DecoderTimeoutSecs int `koanf:"fts_decoder_timeout_secs"`
	// DecoderMaxAttempts bounds the tika driver's retry count against
	// transient failures (network errors, 5xx) before degrading (#697).
	// 0/unset = 2 (one retry), matching the reference implementation's own
	// Tika plugin default. Not used by the script driver, which has no
	// retry - a script error is always a hard failure.
	DecoderMaxAttempts int `koanf:"fts_decoder_max_attempts"`

	// DedupBodyParts skips re-tokenizing a body part whose normalized text
	// content was already indexed for the SAME message (multipart/alternative
	// text+html twins, a quoted block repeated within one body). Opt-in:
	// default false, since the reference implementation has no equivalent and
	// some operators may not want the extra per-part hashing. Cross-message
	// dedup is out of scope - it cannot be done without breaking per-message
	// search correctness (a term's posting list must include every message
	// that actually contains it). See #669.
	DedupBodyParts bool `koanf:"fts_dedup_body_parts"`

	// DetectionSampleBytes bounds how many raw bytes of each body/attachment
	// part are read up front to derive its language-detection sample
	// (0 = buildmail's own default). Only matters with 2+ Languages
	// configured. See #696.
	DetectionSampleBytes    int    `koanf:"-"` // resolved from DetectionSampleBytesRaw at load
	DetectionSampleBytesRaw string `koanf:"fts_detection_sample_bytes"`
	// DetectionMinRunes: shortest sample (runes) detection trusts (#696); 0 any.
	DetectionMinRunes int `koanf:"fts_detection_min_runes"`
	// Pre-beta spellings, accepted as aliases and removed after beta.
	LanguageTokenMaxLenAlias             int    `koanf:"fts_language_tokenizer_generic_token_maxlen"`
	LanguageAddressMaxLenAlias           int    `koanf:"fts_language_tokenizer_address_token_maxlen"`
	LanguageTokenizerAlgorithmAlias      string `koanf:"fts_language_tokenizer_generic_algorithm"`
	LanguageTokenizerWB5AAlias           bool   `koanf:"fts_language_tokenizer_generic_wb5a"`
	LanguageTokenizerExplicitPrefixAlias bool   `koanf:"fts_language_tokenizer_generic_explicit_prefix"`
}

// LocksServiceConfig configures the standalone yarilo-locks process.
// Mode "embedded" runs an in-memory server on a Unix socket (standalone deployment).
// Mode "remote" runs a Redis-backed server on TCP+mTLS (backend deployment per tag).
// Empty Mode disables the locks server in this process.
type LocksServiceConfig struct {
	Mode          string `koanf:"mode"`                         // embedded | remote | ""
	Socket        string `koanf:"socket"`                       // embedded: /run/yarilo/locks.sock
	Listen        string `koanf:"listen"`                       // remote: ":9104"
	SocketMode    string `koanf:"socket_mode"`                  // embedded: octal mode of the socket
	SocketGroup   string `koanf:"socket_group"`                 // embedded: group name; empty keeps the process's
	Redis         string `koanf:"redis"`                        // remote: "redis://host:6379/0"
	RedisPassword string `koanf:"redis_password" secret:"true"` // overrides the URL's; ${ENV} from a Secret
	// Sentinel: the master found through these; the db and password still
	// come from Redis, its host is not used (#2505).
	SentinelAddrs    []string       `koanf:"sentinel_addrs"`
	SentinelMaster   string         `koanf:"sentinel_master"`
	SentinelUser     string         `koanf:"sentinel_user"`
	SentinelPassword string         `koanf:"sentinel_password" secret:"true"`
	KeyPrefix        string         `koanf:"key_prefix"`     // remote: default "yarilo:locks:"
	ChannelPrefix    string         `koanf:"channel_prefix"` // remote: default "yarilo:events:"
	Shutdown         ShutdownConfig `koanf:"shutdown"`
	// WaitBackstopMs: how often a queued waiter is tried again when no release
	// announcement came. WakePingMs: how long the release subscription may be
	// silent before it is pinged. WakeRetryMs: the pause between attempts to
	// subscribe again after its connection broke. All positive (#3114, #3117).
	WaitBackstopMs int `koanf:"locks_service_wait_backstop_ms"`
	WakePingMs     int `koanf:"locks_service_wake_ping_ms"`
	WakeRetryMs    int `koanf:"locks_service_wake_retry_ms"`
}

// SocketPerm is the permission the embedded mode's socket gets.
func (c LocksServiceConfig) SocketPerm() sockaddr.Perm {
	return socketPerm(c.SocketMode, c.SocketGroup)
}

// MailServerConfig describes one backend mail server the director routes sessions to.
type MailServerConfig struct {
	Host string `koanf:"host"`
	Port int    `koanf:"port"`
	// Tag groups backends into pools; an empty tag means the default pool.
	Tag string `koanf:"tag"`
	// Vhosts is the ring weight 1..100 for this static backend (#740/#797).
	// 0 = director default; set explicitly so it is a real least_sessions
	// candidate (0 there means drain).
	Vhosts int `koanf:"vhosts"`
}

// DirectorAPIConfig configures the HTTP admin API on yarilo-director.
type DirectorAPIConfig struct {
	Listen      string   `koanf:"listen"`              // default "127.0.0.1:9103"
	Token       string   `koanf:"token" secret:"true"` // Bearer token; supports ${ENV_VAR}
	AllowedNets []string `koanf:"allowed_nets"`        // CIDRs allowed to call the API
	// AuthDisabled is the only way to run the API without a token.
	AuthDisabled bool `koanf:"auth_disabled"`
}

// Gate returns the token and networks the director API checks, or why the
// API must not start.
func (c DirectorAPIConfig) Gate() (string, []*net.IPNet, error) {
	return apiGate("director_service.api", c.Token, c.AuthDisabled, c.AllowedNets)
}

// BackendRegisterConfig configures the co-located pod's director registration
// (#776/#788). It is consumed by the yarilo-backend-reg sidecar (which owns the
// single BACKEND-UP for the pod IP) and by the protocol containers' readiness
// touchers. Empty DirectorAddr disables registration (non-cluster / standalone).
type BackendRegisterConfig struct {
	// DirectorAddr is the director ClusterIP Service "host:port" to
	// register against - any replica; the registration gossips ring-wide.
	DirectorAddr string `koanf:"director_addr"`
	// RegisterInterval paces the sidecar heartbeat (seconds). Must be positive.
	RegisterInterval int `koanf:"register_interval"`
	// Tag places this backend in a routing pool = NFS shard (matches director
	// tags); it is NOT a protocol dimension (#788).
	Tag string `koanf:"tag"`
	// Vhosts is the ring weight. Must be positive.
	Vhosts int `koanf:"vhosts"`

	// ReadinessDir is the shared (emptyDir) directory where each protocol
	// container touches its readiness file and the sidecar reads them (#788).
	// Empty disables the readiness signal (single-process / standalone runs).
	ReadinessDir string `koanf:"readiness_dir"`
	// ReadinessTouchInterval is how often (seconds) a protocol container
	// re-touches its readiness file WHILE ready. Must be positive.
	ReadinessTouchInterval int `koanf:"readiness_touch_interval"`
	// ReadinessStaleAfter: seconds a readiness file may age before the sidecar
	// withholds the heartbeat. Must be positive.
	ReadinessStaleAfter int `koanf:"readiness_stale_after"`
	// ReadinessProtocols is the set of protocol readiness files the sidecar
	// requires fresh before heartbeating (e.g. imap, pop3, submission, lmtp,
	// managesieve). Empty = the sidecar heartbeats unconditionally (no gate).
	// Zero-valued ReadinessTouchInterval / ReadinessStaleAfter default to 5s /
	// 15s in readyfile.Touch / readyfile.AllFresh respectively.
	ReadinessProtocols []string `koanf:"readiness_protocols"`
	// ReconnectBackoffMinMs is the first pause before a reconnect to the
	// director; each failed one doubles it up to ReconnectBackoffMaxMs.
	ReconnectBackoffMinMs int `koanf:"reconnect_backoff_min_ms"`
	ReconnectBackoffMaxMs int `koanf:"reconnect_backoff_max_ms"`
	// DialTimeoutMs bounds one dial of the director.
	DialTimeoutMs int `koanf:"dial_timeout_ms"`
	// BackoffResetIntervals: a connection that lived longer than this many
	// register intervals sends the pause back to the minimum.
	BackoffResetIntervals int `koanf:"backoff_reset_intervals"`
	// LeaveFlushMs: the sidecar's wait after its LEAVE for BACKEND-DOWN to go out.
	LeaveFlushMs int `koanf:"leave_flush_ms"`
}

// DirectorServiceConfig configures the standalone yarilo-director process.
type DirectorServiceConfig struct {
	Listen       string             `koanf:"listen"`
	Shutdown     ShutdownConfig     `koanf:"shutdown"`
	UserExpire   int                `koanf:"user_expire"`   // seconds before user→backend mapping expires; must be positive
	PingInterval int                `koanf:"ping_interval"` // seconds between PING probes; must be positive
	PingTimeout  int                `koanf:"ping_timeout"`  // seconds to wait for PONG before closing; must be positive
	WriteTimeout int                `koanf:"write_timeout"` // seconds to bound a single client push/reply write (#704); 0 = no bound
	MailServers  []MailServerConfig `koanf:"mail_servers"`  // static backend list, loaded at startup
	// Peers is the seed list for joining the self-organizing ring (#750) -
	// "host:port" addresses tried in order until one accepts a DIRECTOR-JOIN.
	// Once joined, membership is maintained automatically via DIRECTOR-ADD/
	// REMOVE propagation, not further seed polling. In k8s this is normally
	// the stable "-director" ClusterIP (kube-proxy guarantees it resolves to
	// *some* live member); a manual list is a valid seed override for
	// non-k8s deployments too.
	Peers []string          `koanf:"peers"`
	API   DirectorAPIConfig `koanf:"api"`
	// RingSecret authenticates incoming DIRECTOR-JOIN requests via
	// HMAC-SHA256 (#750). Supports ${ENV_VAR} - generate one Secret per
	// release the same way director_service.api.token is (see
	// helm/templates/secret-director-ring.yaml). Empty disables ring auth:
	// every JOIN is rejected and this node can only run as a singleton.
	RingSecret string `koanf:"ring_secret" secret:"true"`
	// RingTLSServerName is the TLS ServerName used when dialling ring peers
	// (JOIN + right-neighbor + seed polls) under internal_tls (#753). Ring
	// peers are dialled by ephemeral pod IP, so without a stable name Go would
	// verify the peer cert against the pod IP and fail (no pod-IP SAN). Set it
	// to a name present in every director's internal-tls cert - the chart
	// defaults it to the headless <release>-director-ring Service. Empty with
	// internal_tls enabled and peers configured is a misconfiguration (the ring
	// cannot verify pod-IP peers): the director logs an ERROR at startup.
	RingTLSServerName string `koanf:"ring_tls_server_name"`
	// JoinAllowedNets restricts which source CIDRs a DIRECTOR-JOIN is accepted
	// from (#773) - the exact pattern of api.allowed_nets: empty = allow all
	// (unchanged behaviour), otherwise the joiner's source IP must fall inside
	// one of the listed networks or the JOIN is rejected before the HMAC
	// challenge even begins. A cheap first-line filter that keeps the ring-join
	// surface off untrusted networks; the dial-back check and HMAC proof are the
	// per-peer identity controls layered behind it.
	JoinAllowedNets []string `koanf:"join_allowed_nets"`
	// MinMembers is an install-time warning threshold only ("fewer members
	// than this = no state redundancy") - it never refuses service at any
	// member count. Default 3 (matches the reference's recommended minimum
	// for the degradation ladder to have real redundancy at rest).
	MinMembers int `koanf:"min_members"`
	// AntiEntropyInterval: seconds between membership snapshot re-broadcasts (#759).
	// Unset 3; 0 turns it off.
	AntiEntropyInterval int `koanf:"anti_entropy_interval"`
	// SeedPollInterval: seconds between seed re-polls after a join (#759), easing to
	// seed_poll_idle_interval at min_members. 0 joins once, without polling.
	SeedPollInterval int `koanf:"seed_poll_interval"`
	// JoinReadyWait: most seconds a director with peers waits for its first join
	// before it reports ready (#3140). 0 does not wait.
	JoinReadyWait int `koanf:"join_ready_wait"`
	// BackendExpire: seconds a lease-managed backend may miss heartbeats before it
	// leaves the ring (#776). 0 never expires one.
	BackendExpire int `koanf:"backend_expire"`
	// BackendUnreachableReporters: distinct login proxies whose reports evict a
	// backend early (#782); one login replica needs 1. 0 never evicts early.
	BackendUnreachableReporters int `koanf:"backend_unreachable_reporters"`
	// BackendUnreachableWindow is the sliding window (seconds) over which those
	// distinct reports must arrive to corroborate. 0 never evicts early.
	BackendUnreachableWindow int `koanf:"backend_unreachable_window"`
	// SeedPollIdleInterval: seed re-poll seconds at min_members (#765), clamped up to
	// seed_poll_interval. Must be positive.
	SeedPollIdleInterval int `koanf:"seed_poll_idle_interval"`
	// TombstoneTTL: seconds a dead member's tombstone is kept (#765). Unset 600; 0 keeps it.
	TombstoneTTL int `koanf:"tombstone_ttl"`
	// UsernameHashLowercase lowercases usernames before hashing/keying them
	// for ring routing, sticky assignments and admin overrides (#738).
	// Matches the reference implementation's default hash template - two
	// spellings of the same account ("User@d.test" / "user@d.test")
	// otherwise land on different backends. Default: true. Migration note:
	// enabling this on an already-running cluster changes hashes for any
	// mixed-case usernames; their existing sticky entries just expire
	// naturally via TTL (director_service.user_expire) - no special
	// migration step is needed.
	UsernameHashLowercase bool `koanf:"username_hash_lowercase"`
	// UsernameHash is the username→hash-key template (#850), mirroring the reference
	// director_username_hash expression so an existing value migrates verbatim:
	// %u (whole user), %n (local part, before first '@'), %d (domain, after first '@'),
	// each with an optional %L lowercase modifier, plus %% for a literal percent.
	// Examples: "%Lu" (default, whole username lowercased), "%u" (case-sensitive),
	// "%Ld" (route the whole domain to one backend - shared-mailbox/ACL locality),
	// "%Ln" (local part only, for alias-domain installs). Empty derives the template
	// from username_hash_lowercase (%Lu / %u) for byte-identical back-compat. When set,
	// it - not the bool - governs case-folding. Invalid templates fail loudly at startup.
	UsernameHash     string `koanf:"username_hash"`
	AssignmentPolicy string `koanf:"assignment_policy"` // hash | least_sessions (#797) | domain (#1943); default hash
	// DomainExpire is how long (seconds) a domain keeps its backend with no
	// session on it, under assignment_policy: domain. Its own knob rather than
	// the user TTL: a domain forgotten between two logins is placed again
	// elsewhere, and a shared mailbox loses the affinity it was given (#1943).
	DomainExpire int `koanf:"director_domain_expire"`
	// DomainRebalancePercent is how far the busiest backend of a tag may rise
	// above the quietest, in percent, before one domain is moved down; 0 never
	// moves one. DomainRebalanceInterval is how often that is judged and
	// DomainRebalanceCooldown how long a moved domain is left alone.
	// DomainRebalanceMinSessions is how many sessions the busiest backend must
	// carry before a spread moves anything; 0 judges any load (#2494).
	DomainRebalancePercent     int `koanf:"director_domain_rebalance_percent"`
	DomainRebalanceMinSessions int `koanf:"director_domain_rebalance_min_sessions"`
	DomainRebalanceInterval    int `koanf:"director_domain_rebalance_interval"`
	DomainRebalanceCooldown    int `koanf:"director_domain_rebalance_cooldown"`
	// UserKickDelay: seconds an admin-initiated kick waits before USER-KICKED (#740).
	// Unset 2; 0 kicks immediately.
	UserKickDelay int `koanf:"user_kick_delay"`
	// UserKillTimeout: seconds a held LOOKUP waits for a kill to confirm before it
	// falls through with a WARN (#847). Must be positive.
	UserKillTimeout int `koanf:"user_kill_timeout"`
	// UserKillConfirmGrace: seconds the session count must stay at zero before a
	// kill is confirmed (#847). 0 confirms on the first zero.
	UserKillConfirmGrace int `koanf:"user_kill_confirm_grace"`
	// MaxParallelKicks: sessions kicked per batch when a backend goes down (#740).
	// Unset 100; 0 kicks all at once.
	MaxParallelKicks int `koanf:"max_parallel_kicks"`
	// MaxParallelMoves: user moves in flight during a graceful flush (#849). 0 is
	// unlimited.
	MaxParallelMoves int `koanf:"max_parallel_moves"`
	// FlushProgram is an optional external executable run once per user AFTER a
	// deliberate relocation (an admin USER-MOVE or a graceful evacuation) has been
	// confirmed ring-wide - i.e. after the user's old sessions are gone (#848).
	// Operators hook mailbox-cache flush, external session cleanup, metrics, etc.
	// It is invoked as: flush_program FLUSH <username> <username_hash> <old_backend>
	// <new_backend>, best-effort and asynchronous with a bounded timeout - a slow or
	// failing hook is logged, never blocks the ring/LOOKUP, and never fails the move.
	// Only the director that originated the move runs it (mirrors the reference's
	// self-initiated semantics); mass/reactive paths (backend-down, --force flush) do
	// NOT trigger it. Empty = disabled (default). The reference's director_flush_socket.
	FlushProgram string `koanf:"flush_program"`
	// FlushProgramTimeoutSeconds bounds one flush_program run (#1352). Must be positive.
	FlushProgramTimeoutSeconds int `koanf:"flush_program_timeout"`

	// Time bounds of the director's own work. Seconds unless the key ends in
	// _ms; each must be positive.
	BackendSyncCooldown      int `koanf:"backend_sync_cooldown"`        // least time between two backend snapshot pulls on one ring connection
	BackendTombTTL           int `koanf:"backend_tomb_ttl"`             // how long a removed backend blocks a stale snapshot, on top of backend_expire
	FlushWaitDelay           int `koanf:"flush_wait_delay"`             // how long a killed flush_program may still hold its output pipes
	KickBatchPauseMs         int `koanf:"kick_batch_pause_ms"`          // pause between two max_parallel_kicks batches
	PeerReconnectBackoffMin  int `koanf:"peer_reconnect_backoff_min"`   // first wait before polling the seeds again after a failed join
	PeerReconnectBackoffMax  int `koanf:"peer_reconnect_backoff_max"`   // the wait doubles up to this; not below peer_reconnect_backoff_min
	PeerReconnectFirstWaitMs int `koanf:"peer_reconnect_first_wait_ms"` // wait after a seed answered with this director itself
	LeaveFlushMs             int `koanf:"leave_flush_ms"`               // time given to the leave announcement before the drain on shutdown
	PeerDialTimeout          int `koanf:"peer_dial_timeout"`            // dial to a ring peer (and its silence in a join), and to the director from a login process
	DialBackTimeout          int `koanf:"dial_back_timeout"`            // the whole dial-back exchange that checks a joining peer
	PeerFetchTimeout         int `koanf:"peer_fetch_timeout"`           // admin API read of a peer's ring status
	PeerReadDeadline         int `koanf:"peer_read_deadline"`           // reading a joining peer's answer to the challenge
	PeerWriteDeadline        int `koanf:"peer_write_deadline"`          // one line or PING written to a ring peer
	PeerQuitWriteDeadline    int `koanf:"peer_quit_write_deadline"`     // the QUIT written before a deliberate close; not above peer_write_deadline
	TickMs                   int `koanf:"tick_ms"`                      // least period of the session refresh and backend expiry passes, and the pause between ring retries
	UserKillTickMinMs        int `koanf:"user_kill_tick_min_ms"`        // least period of the user-kill sweep
	PeerProbeTimeoutMs       int `koanf:"peer_probe_timeout_ms"`        // one probe of a neighbour whose connection dropped, dial and handshake

	// Counts and limits of the director's own work; each must be positive.
	PeerDialAttempts         int `koanf:"peer_dial_attempts"`          // dials of the right neighbour before it is skipped as dead
	PeerProbeAttempts        int `koanf:"peer_probe_attempts"`         // probes of a neighbour whose connection dropped before it is declared dead
	BackendSyncMismatchTicks int `koanf:"backend_sync_mismatch_ticks"` // anti-entropy ticks a backend-set mismatch must last before a snapshot is pulled
	RingSeenWindow           int `koanf:"ring_seen_window"`            // ring events remembered per generation to drop duplicates
	DomainAssignAttempts     int `koanf:"domain_assign_attempts"`      // picks under the domain policy when a move races the claim
	BackendDefaultVhosts     int `koanf:"backend_default_vhosts"`      // ring weight of a backend that names none; 1 to 100
}

// IMAPLoginServiceConfig configures the yarilo-imap-login proxy.
// BackendAddr, when set, bypasses director LOOKUP and routes every
// session directly to this address (standalone k8s deployments).
// Leave empty in director deployments - set DirectorAddr instead.
//
// Precedence (#735): BackendAddr wins when both are set - an explicit
// standalone override always takes priority over director mode. This is
// login.Options' existing behavior (internal/login/server.go), kept
// unchanged; matches the direction #741 settles on for lmtp-login too.
type IMAPLoginServiceConfig struct {
	BackendAddr string `koanf:"backend_addr"`
	// DirectorAddr enables director mode: per-session LOOKUP via
	// yarilo-director (e.g. "yarilo-director:9102"). Ignored when
	// BackendAddr is set. At least one of BackendAddr/DirectorAddr must be
	// set (#735 - an empty DirectorAddr previously silently fell back to
	// this process's own DirectorService.Listen, dialing localhost where
	// no director runs).
	DirectorAddr string `koanf:"director_addr"`
	// BackendPort overrides the port returned by a director LOOKUP (the
	// backend's protocol-specific containerPort may differ from what the
	// director's ring tracks). 0 = use the LOOKUP result port as-is.
	BackendPort int `koanf:"backend_port"`
	// DirectorTag restricts LOOKUP to backends carrying this tag (#737).
	// Must match the tag of the backend pool this login Deployment serves
	// (DEPLOYMENT.md: one login pod = one tag-pool). "" = the untagged pool.
	DirectorTag string `koanf:"director_tag"`
}

// JMAPServiceConfig configures the yarilo-jmap backend.
type JMAPServiceConfig struct {
	// AuthMasterAddr is the yarilo-auth MASTER-protocol listener, the one
	// auth_service.master_listen exposes. userdb lookups speak that protocol;
	// the client listener in auth_service.addr answers a different handshake,
	// so pointing this at it fails every lookup with a malformed VERSION.
	// Empty falls back to the resolver's template defaults, which is only
	// correct when every user's storage matches the templates.
	AuthMasterAddr string `koanf:"auth_master_addr"`
}

// JMAPLoginServiceConfig mirrors IMAPLoginServiceConfig for the JMAP proxy.
// The hop it fronts is per-request HTTP rather than a byte pipe, so the same
// fields select the route while the transport differs.
type JMAPLoginServiceConfig struct {
	BackendAddr  string `koanf:"backend_addr"`
	DirectorAddr string `koanf:"director_addr"`
	BackendPort  int    `koanf:"backend_port"`
	DirectorTag  string `koanf:"director_tag"`
	// WebSocketTicketKey signs WebSocket tickets; every jmap-login replica
	// needs the same one.
	WebSocketTicketKey string `koanf:"websocket_ticket_key" secret:"true"`
	// ClientIPHeader names the header a proxy in general.haproxy's trusted
	// networks puts the client address in; empty reads none.
	ClientIPHeader string `koanf:"client_ip_header"`

	// HTTPReadHeaderTimeout, HTTPTimeout and HTTPIdleTimeout bound the client
	// side, seconds: a request's headers, a request's read and its response's
	// write, and a kept-alive connection with no request.
	HTTPReadHeaderTimeout int `koanf:"http_read_header_timeout"`
	HTTPTimeout           int `koanf:"http_timeout"`
	HTTPIdleTimeout       int `koanf:"http_idle_timeout"`
	// BackendIdleConnTimeout, BackendResponseHeaderTimeout and
	// BackendIdleConns shape the pool to the backends: seconds an idle
	// connection is kept, seconds to wait for a response's headers, idle
	// connections kept to each backend.
	BackendIdleConnTimeout       int `koanf:"backend_idle_conn_timeout"`
	BackendResponseHeaderTimeout int `koanf:"backend_response_header_timeout"`
	BackendIdleConns             int `koanf:"backend_idle_conns"`
	// BackendRetryWindow is how long a request that never reached its backend
	// keeps being tried against the backend the director names, seconds; 0
	// turns the retry off (docs-internal#550).
	BackendRetryWindow int `koanf:"backend_retry_window"`
	// BackendDialTimeout bounds a connection to a backend, the TLS handshake
	// included, seconds: a crashed pod leaves an address nothing answers on.
	BackendDialTimeout int `koanf:"backend_dial_timeout"`
	// BackendUserTimeout is how long data to a backend may stay unacknowledged
	// or untaken before the kernel drops the connection, seconds; it is also
	// the keepalive idle and interval. 0 leaves the kernel's own (#2988).
	BackendUserTimeout int `koanf:"backend_user_timeout"`
	// PushBackendPing is how often the backend leg of a push stream is asked
	// for a sign of life, seconds; PushBackendSilence is how long it may stay
	// silent before it is taken as lost and reconnected.
	PushBackendPing    int `koanf:"push_backend_ping"`
	PushBackendSilence int `koanf:"push_backend_silence"`
	// PushReconnectWindow is how long an EventSource or WebSocket whose backend
	// went away keeps being reconnected, seconds; 0 closes it at once.
	PushReconnectWindow int `koanf:"push_reconnect_window"`
	// ShutdownPollMs is how often a draining jmap-login closes the connections
	// that have sent no request, milliseconds.
	ShutdownPollMs int `koanf:"shutdown_poll_ms"`
	// KickRetryMs is the pause before a dropped kick source, warden or the
	// director, is dialled again, milliseconds.
	KickRetryMs int `koanf:"kick_retry_ms"`
	// CORSMaxAge is how long a browser may keep a preflight answer, seconds.
	CORSMaxAge int `koanf:"cors_max_age"`
}

// POP3LoginServiceConfig mirrors IMAPLoginServiceConfig for the POP3 proxy.
type POP3LoginServiceConfig struct {
	BackendAddr  string `koanf:"backend_addr"`
	DirectorAddr string `koanf:"director_addr"`
	BackendPort  int    `koanf:"backend_port"`
	DirectorTag  string `koanf:"director_tag"`
}

// SubmissionLoginServiceConfig mirrors IMAPLoginServiceConfig for the Submission proxy.
type SubmissionLoginServiceConfig struct {
	BackendAddr  string `koanf:"backend_addr"`
	DirectorAddr string `koanf:"director_addr"`
	BackendPort  int    `koanf:"backend_port"`
	DirectorTag  string `koanf:"director_tag"`
}

// ManageSieveLoginServiceConfig configures the yarilo-managesieve-login proxy (RFC 5804).
type ManageSieveLoginServiceConfig struct {
	// BackendAddr is the fixed address of the yarilo-managesieve backend.
	BackendAddr string `koanf:"backend_addr"`
	// DirectorAddr / BackendPort - see IMAPLoginServiceConfig.
	DirectorAddr string `koanf:"director_addr"`
	BackendPort  int    `koanf:"backend_port"`
	DirectorTag  string `koanf:"director_tag"`
	// HAProxy is the pre-2.4.7 spelling of services.managesieve_login.haproxy_protocol.
	HAProxy bool `koanf:"haproxy_protocol"`
	// HAProxyTimeout is the read deadline for the PROXY header in seconds.
	HAProxyTimeout int `koanf:"haproxy_timeout"`
	// HAProxyNets is the pre-2.4.7 spelling of general.haproxy.haproxy_trusted_networks
	// for this proxy; read through ManageSieveHAProxyNets.
	HAProxyNets []string `koanf:"haproxy_trusted_nets"`
	// ownNets is set at load when the file names HAProxyNets and not the general key.
	ownNets bool
}

// ManageSieveHAProxyNets is the PROXY trusted networks of yarilo-managesieve-login:
// the general key, or the proxy's own pre-2.4.7 key when the file sets only that.
func (c *Config) ManageSieveHAProxyNets() []string {
	if c.ManageSieveLoginService.ownNets {
		return c.ManageSieveLoginService.HAProxyNets
	}
	return c.General.HAProxy.HAProxyTrustedNetworks
}

// resolveManageSieveHAProxyKeys names the proxy's own PROXY keys, kept only for
// configs written before they joined the general ones, and picks the networks.
func resolveManageSieveHAProxyKeys(k *koanf.Koanf, cfg *Config) {
	m := &cfg.ManageSieveLoginService
	if k.Exists("managesieve_login_service.haproxy_trusted_nets") {
		slog.Warn("config: deprecated key accepted",
			"key", "managesieve_login_service.haproxy_trusted_nets", "use", "general.haproxy.haproxy_trusted_networks")
		if k.Exists("general.haproxy.haproxy_trusted_networks") || k.Exists("general.haproxy.trusted_nets") {
			slog.Warn("config: managesieve_login_service.haproxy_trusted_nets and general.haproxy.haproxy_trusted_networks are both set; using the general one")
		} else {
			m.ownNets = true
		}
	}
	if m.HAProxy {
		slog.Warn("config: deprecated key accepted",
			"key", "managesieve_login_service.haproxy_protocol", "use", "services.managesieve_login.haproxy_protocol")
	}
}

// ValidateBackendOrDirector requires at least one of a login/proxy
// component's BackendAddr (standalone) or DirectorAddr (director mode) to
// be set (#735) - an empty DirectorAddr previously let these components
// silently fall back to this process's own in-process director bind
// address (DirectorService.Listen), dialing localhost where no director
// runs, rather than failing loudly at startup. component names the config
// section in the error message (e.g. "imap_login_service").
func ValidateBackendOrDirector(component, backendAddr, directorAddr string) error {
	if backendAddr == "" && directorAddr == "" {
		return fmt.Errorf("%s: set either backend_addr (standalone) or director_addr (director mode)", component)
	}
	return nil
}

// ManageSieveProtocolConfig holds ManageSieve protocol-level behaviour settings.
type ManageSieveProtocolConfig struct {
	// MailMaxUserIPConnections overrides general.limits for this protocol;
	// unset takes general's, 0 is unlimited (#2457).
	MailMaxUserIPConnections *int `koanf:"mail_max_userip_connections"`
	// MaxScriptSizeAlias is the pre-beta duplicate of sieve.sieve_max_script_size:
	// two keys for one limit, in two sections. The sieve key is the one that
	// stays (#1286); this spelling is accepted and folded onto it, and the two
	// set to different values refuse startup like any other pair.
	//
	// Removal rather than rename, which is why it is not in packages 1-2:
	// deleting a key changes which knob wins when both are set, and that has to
	// be decided rather than pattern-matched.
	MaxScriptSizeAlias int `koanf:"max_script_size"`
	// MaxInvalidCommands is the number of unrecognised pre-auth commands
	// after which the server sends BYE and closes the connection. Default: 3.
	MaxInvalidCommands int `koanf:"max_invalid_commands"`
	// MaxLineLength bounds, in bytes, a command line and every literal but a
	// script's body, which sieve_max_script_size bounds. 0 = 65536.
	MaxLineLength int `koanf:"managesieve_max_line_length"`
	// SessionSurvival switches ManageSieve session survival as a whole; false
	// works as before it: no resume ticket, a broken backend leg ends the session.
	SessionSurvival SessionSurvival `koanf:"session_survival"`
}

// LMTPLoginServiceConfig configures the yarilo-lmtp-login proxy.
type LMTPLoginServiceConfig struct {
	// BackendAddr is used in standalone mode: fixed address of the yarilo-lmtp
	// backend. Ignored when DirectorAddr is set.
	BackendAddr string `koanf:"backend_addr"`

	// DirectorAddr enables director mode: per-recipient LOOKUP via yarilo-director.
	// When set, BackendAddr is ignored and each RCPT TO triggers a LOOKUP request.
	DirectorAddr string `koanf:"director_addr"`
	// DirectorTag restricts LOOKUP to backends carrying this tag (#737).
	// "" = the untagged pool, not "any tag" - there is no full-ring mode.
	DirectorTag string `koanf:"director_tag"`
	// BackendPort overrides the port returned by a director LOOKUP. 0 = use as-is.
	BackendPort int `koanf:"backend_port"`
}

// BackendAPIConfig configures the yarilo-backend-api process -
// the backend-plane HTTP admin surface (dict / acl / quota /
// folder / user / mailbox / ...). One instance runs per backend
// tag (or one per standalone deployment, where it serves the
// single combined session pod).
//
// The director-plane HTTP admin (ring / backends / users / peers)
// is hosted by yarilo-director on its own port; the yarctl
// CLI surfaces both through nested subcommands (`yarctl
// director ...` vs `yarctl backend ...`).
type BackendAPIConfig struct {
	// IndexRebuildLockTTL: seconds of lease of the folder lock an index rebuild
	// holds; a held lock renews it every third. Unset 90.
	IndexRebuildLockTTL int `koanf:"index_rebuild_lock_ttl"`
	// IndexRebuildLockWait: seconds a rebuild waits for the folder lock; above
	// storage.mail_lock_ttl, the lease of the sessions it waits on. Unset 60.
	IndexRebuildLockWait int `koanf:"index_rebuild_lock_wait"`
	// CryptJobLockTTL: seconds of lease of a user's crypt job lock and of the
	// folder locks the split takes; a held lock renews it every third. Unset 60.
	CryptJobLockTTL int `koanf:"crypt_job_lock_ttl"`
	// CryptJobLockWait: seconds a crypt job waits for a running one; above
	// CryptJobLockTTL. Unset 80.
	CryptJobLockWait int `koanf:"crypt_job_lock_wait"`
	// UserLockTTL: seconds of lease of the lock on one user's account a user
	// command holds. Unset 30.
	UserLockTTL int `koanf:"user_lock_ttl"`
	// UserLockWait: seconds a user command waits for it; above UserLockTTL.
	// Unset 35.
	UserLockWait int      `koanf:"user_lock_wait"`
	Listen       string   `koanf:"listen"`              // "127.0.0.1:9105" default
	Token        string   `koanf:"token" secret:"true"` // Bearer token; supports ${ENV_VAR} via koanf
	AllowedNets  []string `koanf:"allowed_nets"`        // CIDRs allowed to call the API
	// AuthDisabled is the only way to run the API without a token.
	AuthDisabled bool `koanf:"auth_disabled"`

	// AuthMasterAddr is the yarilo-auth master-protocol listener
	// (typically the same `yarilo-auth.<release>:9102` the
	// auth_service.master_listen config exposes). When non-empty,
	// yarilo-backend-api dials it at startup via pkg/authclient and
	// enriches `/api/backend/user/info` with userdb fields plus
	// serves `/api/backend/user/iterate`. Empty disables both
	// surfaces - useful for dev / smoke runs that have no
	// yarilo-auth instance to talk to.
	AuthMasterAddr string `koanf:"auth_master_addr"`
}

// ShutdownConfig controls graceful shutdown behaviour.
type ShutdownConfig struct {
	SessionGracePeriod int `koanf:"session_grace_period"` // seconds to drain sessions before exit
	KillTimeout        int `koanf:"kill_timeout"`         // seconds after grace before SIGKILL
}

// AuthConfig is the auth section: the passdb chain and master users.
type AuthConfig struct {
	Passdb []PassdbEntry `koanf:"passdb"`

	// Mechanisms are the SASL mechanisms the server offers, by their protocol
	// names, the same in every protocol; a -PLUS variant follows its base
	// mechanism. Unset offers what the passdb chain can serve. A login with a
	// mechanism outside the list is refused as unsupported (owner, 2026-12-05).
	Mechanisms []string `koanf:"mechanisms"`

	// MasterUsers groups master-user impersonation
	// settings. Disabled by default - distinct SASL PLAIN authzid
	// is rejected by every protocol entry point (IMAP, POP3,
	// Submission, wire yarilo-auth) until Enabled is flipped to
	// true. When disabled, all other fields in this group are
	// ignored even if populated.
	MasterUsers MasterUsersConfig `koanf:"master_users"`

	// MaxAttempts is the number of authentication attempts a client may
	// make on a single connection before the server sends BYE / -ERR and
	// closes. Applies to IMAP and POP3; SMTP submission always closes after
	// the first failure. Default 3.
	MaxAttempts int `koanf:"auth_max_attempts"`
	// MaxAttemptsAlias is the pre-prefix spelling, kept so a config written
	// against it still parses.
	MaxAttemptsAlias int `koanf:"max_attempts"`

	// UsernameFormat is applied to every username yarilo-auth is asked about
	// before any passdb or userdb lookup; the result is the canonical user,
	// the name as given stays in original_user. Templates as pkg/userfmt;
	// "%u" keeps the name as given. Default "%Lu".
	UsernameFormat string `koanf:"auth_username_format"`

	// FailureDelaySeconds is the timing-leak mitigation: every
	// failed auth reply (wrong password, unknown user, malformed
	// SASL response) is held back this many seconds before
	// surfacing to the client. The delay equalises response time
	// across success / fail / unknown-user code paths so an
	// attacker cannot use timing to enumerate users or distinguish
	// "user exists, wrong password" from "user does not exist".
	//
	// Default 2 (seconds). Set to 0 to disable (mainly for test
	// speed - production should always have it >0).
	FailureDelaySeconds      int `koanf:"auth_failure_delay"`
	FailureDelaySecondsAlias int `koanf:"failure_delay"`

	// InternalFailureDelayMs is the matching delay for INTERNAL
	// failures - passdb backend down, SQL connection refused, etc.
	// Separate knob because internal failures often retry and the
	// operator may want a shorter back-off than the user-facing
	// FailureDelay. Default 2000ms.
	InternalFailureDelayMs int `koanf:"internal_failure_delay_ms"`

	// Cache groups passdb / userdb cache settings. Disabled by
	// default (cache_size empty/0).
	Cache AuthCacheConfig `koanf:"cache"`

	// Penalty groups the cross-pod IP-bound auth-fail backoff.
	// Opt-in: Enabled=false skips both Lookup and Update entirely
	// (every auth runs at full speed regardless of prior fails).
	// When enabled, requires the warden service to be reachable.
	Penalty AuthPenaltyConfig `koanf:"penalty"`

	// Token configures the one-time session token issued by yarilo-auth
	// after a successful passdb check and consumed by the backend to
	// enter authenticated state without re-running passdb.
	Token AuthTokenConfig `koanf:"token"`

	// Policy groups the external HTTP policy-server hook (wforce-
	// compatible). URL="" disables.
	Policy AuthPolicyConfig `koanf:"policy"`

	// OAuth2 is the list of configured OAuth providers. Each entry
	// builds one passdb that participates in the chain alongside
	// the SQL passdbs in Passdb. Empty list disables the
	// OAUTHBEARER SASL mechanism.
	OAuth2 []OAuth2Entry `koanf:"oauth2"`
}

// OAuth2Mode picks the validation transport.
type OAuth2Mode string

const (
	// OAuth2ModeLocalJWT verifies the bearer token's signature
	// locally against a cached JWKS.
	OAuth2ModeLocalJWT OAuth2Mode = "local"
	// OAuth2ModeIntrospection calls an RFC 7662 introspection
	// endpoint. Transport sub-mode picks the request shape.
	OAuth2ModeIntrospection OAuth2Mode = "introspection"
	// OAuth2ModeTokeninfo calls a Google-style tokeninfo endpoint.
	OAuth2ModeTokeninfo OAuth2Mode = "tokeninfo"
	// OAuth2ModeDiscovery auto-resolves jwks_uri /
	// introspection_endpoint from the IdP's OIDC discovery
	// document at `<issuer>/.well-known/openid-configuration`.
	OAuth2ModeDiscovery OAuth2Mode = "discovery"
)

// OAuth2Entry configures one OAuth provider. The required fields
// depend on Mode:
//
//   - local         → JWKSURL
//   - introspection → IntrospectionURL (+ ClientID/ClientSecret)
//   - tokeninfo     → TokeninfoURL
//   - discovery     → IssuerURL
//
// Username / Issuers / Audience / Scope / Active / Grace fields
// apply across modes.
// One rule for the whole section: every key carries the oauth2_ prefix.
// Where the reference has a key, the reference spelling is used
// (oauth2_scope, oauth2_username_attribute, oauth2_active_attribute,
// oauth2_active_value, oauth2_fields, oauth2_username_validation_format,
// oauth2_introspection_url, oauth2_tokeninfo_url, oauth2_client_id,
// oauth2_client_secret, oauth2_introspection_mode). Where it has none, the
// name is OURS under the section-prefix rule, not a reference name invented
// for it: oauth2_jwks_url and oauth2_issuer_url describe a local-validation
// setup the reference expresses as oauth2_openid_configuration_url, and
// oauth2_mode / oauth2_audience / oauth2_prefer_introspection /
// oauth2_http_timeout_ms / oauth2_token_expire_grace_seconds have no reference
// counterpart at all. oauth2_issuers IS a reference key in 2.4.4
// and belongs to the first group -- corrected here so the comment and the
// inventory agree, because a classification that drifts reads as permission to
// change the key.
//
// Half a section prefixed and half bare was the alternative, and it is the
// inconsistency this package exists to end.
type OAuth2Entry struct {
	// Mode picks the validation transport. REQUIRED.
	Mode OAuth2Mode `koanf:"oauth2_mode"`

	// Endpoints - one of these must be set, per Mode.
	JWKSURL          string `koanf:"oauth2_jwks_url"`
	IntrospectionURL string `koanf:"oauth2_introspection_url"`
	TokeninfoURL     string `koanf:"oauth2_tokeninfo_url"`
	IssuerURL        string `koanf:"oauth2_issuer_url"`

	// IntrospectionMode controls the introspection request shape.
	// One of "post" (default - RFC 7662), "auth", "get".
	IntrospectionMode string `koanf:"oauth2_introspection_mode"`

	// PreferIntrospection (discovery mode only) - when true,
	// prefers the introspection endpoint over JWKS when both are
	// advertised in the discovery document.
	PreferIntrospection bool `koanf:"oauth2_prefer_introspection"`

	// ClientID / ClientSecret authenticate the introspection call
	// itself. Ignored in JWKS and tokeninfo modes.
	ClientID     string `koanf:"oauth2_client_id"`
	ClientSecret string `koanf:"oauth2_client_secret" secret:"true"`

	// Issuers is the allow-list of `iss` claim values. Empty =
	// no check (any signed token from a key in JWKS passes).
	// In discovery mode the document's iss is auto-added.
	Issuers []string `koanf:"oauth2_issuers"`

	// Audience is the required `aud` claim. Empty = no check.
	Audience string `koanf:"oauth2_audience"`

	// Scopes lists scopes every token MUST carry. Empty = no
	// check.
	Scopes []string `koanf:"oauth2_scope"`

	// UsernameAttribute is the response/claim name resolving to
	// the mail user. Default "email".
	UsernameAttribute string `koanf:"oauth2_username_attribute"`

	// UsernameValidationFormat is the template applied to the
	// SASL authzid before comparing to the username claim.
	// Default "%{user}" (identity). Supports %u, %{user}, %Lu,
	// %n, %Ln, %d, %Ld.
	UsernameValidationFormat string `koanf:"oauth2_username_validation_format"`

	// ActiveAttribute / ActiveValue - optional check. The claim
	// named by ActiveAttribute must be present (and equal
	// ActiveValue if non-empty) for the login to succeed.
	ActiveAttribute string `koanf:"oauth2_active_attribute"`
	ActiveValue     string `koanf:"oauth2_active_value"`

	// ExtraFields are the claim names that get projected back
	// onto the auth response as userdb_<claim> fields.
	ExtraFields []string `koanf:"oauth2_fields"`

	// TokenExpireGraceSeconds tolerates clock skew. Default 60.
	TokenExpireGraceSeconds int `koanf:"oauth2_token_expire_grace_seconds"`

	// HTTPTimeoutMs caps the validation round-trip (introspection
	// / tokeninfo / discovery / JWKS-refresh). Default 5000.
	HTTPTimeoutMs int `koanf:"oauth2_http_timeout_ms"`

	// GrantURL is the token endpoint a plaintext login's password is
	// exchanged at (password grant); needs ClientID and https.
	GrantURL string `koanf:"oauth2_grant_url"`

	// LocalKeys are operator-provisioned verification keys for mode local,
	// tried before the JWKS; with them the JWKS is optional.
	LocalKeys []OAuth2LocalKey `koanf:"oauth2_local_keys"`

	// ForceIntrospection makes IntrospectionURL decide even when the
	// tokeninfo or grant reply already names the user.
	ForceIntrospection bool `koanf:"oauth2_force_introspection"`

	// TLSCA is a PEM file of the CAs this entry's HTTPS calls trust, in
	// place of the system roots. Empty = system roots.
	TLSCA string `koanf:"oauth2_tls_ca"`

	// JWKSUnknownKIDIntervalSeconds spaces the JWKS refreshes an unknown kid
	// may trigger. Default 300; 0 = never refresh for one (#2249).
	JWKSUnknownKIDIntervalSeconds int `koanf:"oauth2_jwks_unknown_kid_interval_seconds"`

	// Pre-beta spellings, accepted as aliases and removed after beta.
	ModeAlias                     string   `koanf:"mode"`
	AudienceAlias                 string   `koanf:"audience"`
	ScopesAlias                   []string `koanf:"scopes"`
	UsernameAttributeAlias        string   `koanf:"username_attribute"`
	UsernameValidationFormatAlias string   `koanf:"username_validation_format"`
	ActiveAttributeAlias          string   `koanf:"active_attribute"`
	ActiveValueAlias              string   `koanf:"active_value"`
	ExtraFieldsAlias              []string `koanf:"extra_fields"`
	TokenExpireGraceSecondsAlias  int      `koanf:"token_expire_grace_seconds"`
	HTTPTimeoutMsAlias            int      `koanf:"http_timeout_ms"`
	JWKSURLAlias                  string   `koanf:"jwks_url"`
	IntrospectionURLAlias         string   `koanf:"introspection_url"`
	TokeninfoURLAlias             string   `koanf:"tokeninfo_url"`
	IssuerURLAlias                string   `koanf:"issuer_url"`
	IntrospectionModeAlias        string   `koanf:"introspection_mode"`
	PreferIntrospectionAlias      bool     `koanf:"prefer_introspection"`
	ClientIDAlias                 string   `koanf:"client_id"`
	ClientSecretAlias             string   `koanf:"client_secret" secret:"true"`
	IssuersAlias                  []string `koanf:"issuers"`
}

// OAuth2LocalKey is one key a token is matched to by its azp claim, alg and
// kid header; a missing azp or kid matches "default".
type OAuth2LocalKey struct {
	Azp string `koanf:"oauth2_local_key_azp"`
	Alg string `koanf:"oauth2_local_key_alg"`
	Kid string `koanf:"oauth2_local_key_kid"`
	// File holds a PEM public key, or for HS* the base64 shared secret.
	File string `koanf:"oauth2_local_key_file"`
}

// AuthPenaltyConfig configures cross-pod IP-bound auth backoff.
// State lives in the warden service so a single attacker IP pays
// the exponential cost across every auth pod they land on.
type AuthPenaltyConfig struct {
	// Enabled toggles the feature. Default false.
	Enabled bool `koanf:"enabled"`
	// Delays are the seconds a login waits at penalty count 1, 2, …; the last
	// one holds past the end. Their number caps the count and their sum is how
	// long a penalty entry lives.
	Delays []int `koanf:"delays"`
}

// MaxCount is the highest penalty count: one per delay.
func (c AuthPenaltyConfig) MaxCount() int { return len(c.Delays) }

// Decay is how long a penalty entry lives after its last update: the sum of
// the delays.
func (c AuthPenaltyConfig) Decay() int {
	sum := 0
	for _, d := range c.Delays {
		sum += d
	}
	return sum
}

// AuthTokenConfig configures the one-time session token that yarilo-auth
// issues after a successful passdb and that the backend consumes via VERIFY
// to enter authenticated state without replaying credentials.
type AuthTokenConfig struct {
	// TTLSeconds is how long the token remains valid for the backend to
	// consume. Default 60 s - enough for the login pod to forward it and
	// the backend to call VERIFY within the same connection setup.
	// auth.token is ours: the reference has no token store, so this key keeps
	// its own name and is not part of the package-2 renames.
	TTLSeconds int `koanf:"ttl_seconds"`
	// Backend selects the token store implementation: "memory" (default,
	// single-pod only) or "redis" (multi-replica safe).
	Backend string `koanf:"backend"`
	// RedisAddr is a Redis URL used when Backend="redis".
	// Format: redis://[password@]host:port/db
	RedisAddr string `koanf:"redis_addr"`
	// RedisPassword overrides the URL's; ${ENV} keeps it out of the ConfigMap.
	RedisPassword string `koanf:"redis_password" secret:"true"`
	// SentinelAddrs and SentinelMaster find the master through Sentinel; the
	// db and password still come from RedisAddr, its host is not used (#2505).
	SentinelAddrs    []string `koanf:"sentinel_addrs"`
	SentinelMaster   string   `koanf:"sentinel_master"`
	SentinelUser     string   `koanf:"sentinel_user"`
	SentinelPassword string   `koanf:"sentinel_password" secret:"true"`
	// KeyPrefix namespaces token keys in Redis (#939). The installation
	// boundary: two installs sharing one Redis need distinct prefixes or their
	// token keys collide. Empty keeps the default "yarilo:authtoken:".
	KeyPrefix string `koanf:"key_prefix"`
}

// AuthPolicyConfig configures the external HTTP policy-server
// hook. URL="" disables the feature.
type AuthPolicyConfig struct {
	// URL is the policy endpoint. Empty disables the hook.
	URL string `koanf:"auth_policy_server_url"`

	// APIHeader is added to every request. Two formats:
	//   "Key: value"  → custom header
	//   "value"       → X-API-Key: value
	APIHeader string `koanf:"auth_policy_server_api_header" secret:"true"`

	// HashMech is the digest for the pwhash field. "sha256"
	// (default) or "sha512". Must match the policy server's
	// configured hash.
	HashMech string `koanf:"auth_policy_hash_mech"`

	// HashNonce is the per-deployment salt. REQUIRED when URL is
	// set; empty nonce is rejected at startup so two deployments
	// don't share pwhash space.
	HashNonce string `koanf:"auth_policy_hash_nonce" secret:"true"`

	// HashTruncateBits caps the MSB bits of the digest. Default
	// 12 (4096 buckets - useful for rate-limit patterns, useless
	// for password recovery). 0 means no truncation.
	HashTruncateBits uint `koanf:"auth_policy_hash_truncate"`

	// TimeoutMs is the HTTP round-trip cap. Default 5000ms.
	TimeoutMs int `koanf:"timeout_ms"`

	// RejectOnFail flips fail-open to fail-closed: when true and
	// the policy server is unreachable / returns malformed JSON,
	// the auth attempt is rejected. Default false (fail-open).
	RejectOnFail bool `koanf:"auth_policy_reject_on_fail"`

	// LogOnly: when true, the client still calls the server and
	// logs decisions, but the decision is NOT enforced - used
	// for shadow-mode rollout before flipping the switch.
	LogOnly bool `koanf:"auth_policy_log_only"`

	// CheckBefore: POST ?command=allow BEFORE the chain runs.
	// Default true.
	CheckBefore bool `koanf:"auth_policy_check_before_auth"`

	// CheckAfter: POST ?command=allow AFTER the chain result is
	// known. Default true.
	CheckAfter bool `koanf:"auth_policy_check_after_auth"`

	// ReportAfter: POST ?command=report fire-and-forget after
	// every decision. Default true.
	ReportAfter bool `koanf:"auth_policy_report_after_auth"`
	// RequestAttributes is the request body: key to value template, a
	// key/subkey nested; %{name} variables (#2317).
	RequestAttributes map[string]string `koanf:"auth_policy_request_attributes"`
	// Pre-beta spellings, accepted as aliases and removed after beta.
	URLAlias              string `koanf:"url"`
	APIHeaderAlias        string `koanf:"api_header" secret:"true"`
	HashMechAlias         string `koanf:"hash_mech"`
	HashNonceAlias        string `koanf:"hash_nonce" secret:"true"`
	HashTruncateBitsAlias uint   `koanf:"hash_truncate_bits"`
	RejectOnFailAlias     bool   `koanf:"reject_on_fail"`
	LogOnlyAlias          bool   `koanf:"log_only"`
	CheckBeforeAlias      bool   `koanf:"check_before"`
	CheckAfterAlias       bool   `koanf:"check_after"`
	ReportAfterAlias      bool   `koanf:"report_after"`
}

// AuthCacheConfig configures the in-process auth cache (LRU
// bytes-bounded). Positive entries hold successful credentials
// verified against the stored HMAC of the password; negative
// entries hold failed lookups (unknown user, wrong password).
// Set cache_size>0 to enable.
type AuthCacheConfig struct {
	// CacheSize caps total payload weight (approximate - includes key + bag +
	// per-entry overhead). Human-readable: a bare integer (bytes) or a 1024-based
	// K/M/G/T suffix (e.g. "100M", "512k") via quota.ParseSize. Empty/0 disables
	// caching. Resolved to bytes at load into cacheSizeBytes; read via
	// CacheSizeBytes.
	CacheSize      string `koanf:"auth_cache_size"`
	CacheSizeAlias string `koanf:"cache_size"`
	cacheSizeBytes int64

	// TTLSeconds is the lifetime of a positive (successful) entry.
	// Default 1800 (30m). Kept tight because yarilo lacks
	// automatic flush hooks from user-management tooling yet
	// (see AUTH-7 backlog), so a shorter window limits staleness
	// exposure for password rotation / user deletion.
	TTLSeconds      int `koanf:"auth_cache_ttl"`
	TTLSecondsAlias int `koanf:"ttl_seconds"`

	// NegativeTTLSeconds is the lifetime of a negative entry: a failed
	// password, or a user the userdb does not know. Default 0, none: a user
	// created after a refused delivery receives the next one at once
	// (#2789; the reference keeps an hour).
	NegativeTTLSeconds      int `koanf:"auth_cache_negative_ttl"`
	NegativeTTLSecondsAlias int `koanf:"negative_ttl_seconds"`

	// OutageTTLSeconds is how long past its lifetime a positive entry may
	// still answer while the passdb or userdb cannot be reached: a transport
	// failure, a timeout, HTTP 5xx or 429, a lost SQL connection. A refusal,
	// a wrong password and a negative entry never answer from it, a bearer
	// token never past its own expiry, a master login never. Default 1800;
	// 0 turns the fallback off.
	OutageTTLSeconds int `koanf:"auth_cache_outage_ttl"`

	// BackendLookupTimeout bounds one login's query to an SQL passdb or
	// userdb, seconds; it must stay below the caller's VERIFY wait so an
	// expired entry can still answer. Default 3.
	BackendLookupTimeout int `koanf:"backend_lookup_timeout"`
	// BackendUnreachableHold is how long a backend that gave no answer is left
	// alone, seconds: its lookups go to the outage path, one per hold goes to
	// the backend as the probe. Default 5.
	BackendUnreachableHold int `koanf:"backend_unreachable_hold"`
	// RedisOpTimeoutMs bounds one operation of the redis driver, milliseconds.
	RedisOpTimeoutMs int `koanf:"redis_op_timeout_ms"`

	// Driver is where the cache lives (#2789): "memory", in this process, as
	// it always was; or "redis", one cache for every yarilo-auth replica, in
	// the token store's Redis (auth.token.backend must be redis). Default
	// memory.
	Driver string `koanf:"driver"`
	// KeyPrefix namespaces the redis driver's keys, as the token store's
	// prefix does its own. Default "yarilo:authcache:".
	KeyPrefix string `koanf:"key_prefix"`
	// DigestKey keys the password digests the redis driver stores, the same on
	// every replica; the chart fills it from a Secret it generates. Unused by
	// the memory driver, whose key is per process.
	DigestKey string `koanf:"digest_key" secret:"true"`
}

// CacheSizeBytes returns the cache size resolved to bytes at load. Zero means
// caching is disabled.
func (a AuthCacheConfig) CacheSizeBytes() int64 { return a.cacheSizeBytes }

// MasterUsersConfig configures the master-user impersonation
// surface. Master-user lets a privileged account log into another
// user's mailbox by sending a SASL PLAIN response with the
// target's identity in authzid. See the internal docs for the wire
// model.
type MasterUsersConfig struct {
	// Enabled is the top-level opt-in. While false, distinct
	// SASL PLAIN authzid is rejected unconditionally - the wire
	// reply is indistinguishable from a wrong-password rejection.
	// Default: false.
	Enabled bool `koanf:"enabled"`

	// Masterdb is the dedicated master-user chain. Entries share
	// the PassdbEntry shape (same SQL drivers, same query syntax)
	// but are only consulted when a SASL PLAIN client sends a
	// distinct authzid - i.e. requests to impersonate another user.
	// A masterdb hit (correct master password) grants impersonation;
	// the regular Passdb chain then runs against the TARGET to
	// fetch their profile.
	//
	// Independently of Masterdb, any regular Passdb entry can flag
	// individual rows as masters by returning `master_user=yes` in
	// the result fields. Both mechanisms coexist.
	Masterdb []PassdbEntry `koanf:"masterdb"`

	// Separator enables the `target<sep>master` SASL PLAIN
	// workaround for legacy clients that cannot supply authzid
	// (older Outlook, some mobile MUAs). The SASL response
	// authid `alice*admin` then routes as if authzid had been
	// `alice` and authid had been `admin`. Empty disables the
	// workaround entirely - only RFC 4616 authzid is honoured.
	// Default `*` - only takes effect when Enabled is true.
	Separator      string `koanf:"auth_master_user_separator"`
	SeparatorAlias string `koanf:"separator"`
}

// PassdbEntry is one backend of a passdb or masterdb chain.
type PassdbEntry struct {
	Driver            string `koanf:"driver"`                         // sqlite | mysql | postgres | passwd-file
	DSN               string `koanf:"dsn" secret:"true"`              // SQL drivers
	PasswdFile        string `koanf:"passwd_file_path"`               // passwd-file driver: path to the file
	PasswordQuery     string `koanf:"passdb_sql_query"`               // custom SELECT; %u/%n/%d substituted as parameters
	UserQuery         string `koanf:"userdb_sql_query"`               // optional userdb lookup; %u/%n/%d substituted
	IterateQuery      string `koanf:"userdb_sql_iterate_query"`       // optional list-users query (admin tooling)
	DefaultPassScheme string `koanf:"passdb_default_password_scheme"` // assumed scheme when stored password has no {SCHEME} prefix (default PLAIN)
	SkipSchema        bool   `koanf:"skip_schema"`                    // do not run CREATE TABLE IF NOT EXISTS on startup

	// SQL pool limits (#886): nil keeps the bounded default, 0 lifts the limit.
	MaxOpenConns    *int `koanf:"max_open_conns"`     // unset per driver; 0 unlimited
	MaxIdleConns    *int `koanf:"max_idle_conns"`     // unset = max_open_conns; 0 keeps none
	ConnMaxLifetime *int `koanf:"conn_max_lifetime"`  // seconds; unset 300; 0 never
	ConnMaxIdleTime *int `koanf:"conn_max_idle_time"` // seconds; unset 60; 0 never

	// static driver: one shared credential + templated fields for every user.
	StaticPassword string            `koanf:"static_password" secret:"true"` // shared password ({SCHEME} or default scheme)
	Nopassword     bool              `koanf:"nopassword"`                    // accept any password (proxy front); requires empty static_password
	Fields         map[string]string `koanf:"fields"`                        // templated fields (%u/%n/%d); userdb_-prefixed → userdb, bare → passdb
	// UsernameFilter limits the entry to matching names: masks split on spaces
	// and commas, * and ?, a leading ! excludes. Empty takes every name.
	UsernameFilter string `koanf:"username_filter"`
	// StaticAllowAllUsers lets a static userdb answer any name; false first
	// asks the passdbs whether the user exists, as the reference does.
	StaticAllowAllUsers bool `koanf:"userdb_static_allow_all_users"`
	// Pre-beta spellings, accepted as aliases and removed after beta.
	// passwd_file_path carries no passdb_ prefix in the reference (verified in
	// 2.4.4 source, package 3), so it is spelled exactly as the reference has
	// it rather than as the pattern would suggest.
	PasswordQueryAlias     string `koanf:"password_query"`
	UserQueryAlias         string `koanf:"user_query"`
	IterateQueryAlias      string `koanf:"iterate_query"`
	DefaultPassSchemeAlias string `koanf:"default_pass_scheme"`
	PasswdFileAlias        string `koanf:"passwd_file"`
}

// StorageConfig is the storage section: the mailbox driver and where mail lives.
type StorageConfig struct {
	// MailLockTTL: seconds of lease of a lock on a user's stored mail (the sdbox
	// and mdbox folder locks, the mdbox map lock, the message cache lock, the
	// ACL file lock); a held lock renews it every third. Unset 30.
	MailLockTTL int `koanf:"mail_lock_ttl"`
	// MailLockWait: seconds a writer waits for one of those locks; above
	// MailLockTTL, so a waiter outlasts a holder that died. Unset 35.
	MailLockWait int `koanf:"mail_lock_wait"`
	// MaildirUIDListLockWait: seconds a writer waits for a maildir folder's
	// uidlist file lock, and for the shared crypt lock on it. Unset 10.
	MaildirUIDListLockWait int `koanf:"maildir_uidlist_lock_wait"`
	// MaildirCryptSwapLockWait: seconds the maildir crypt swap waits for the
	// folder's crypt lock. Unset 2.
	MaildirCryptSwapLockWait int `koanf:"maildir_crypt_swap_lock_wait"`
	// IndexStumpLockWaitMs: milliseconds a reader waits for an index's stump
	// lock. Unset 500.
	IndexStumpLockWaitMs int `koanf:"index_stump_lock_wait_ms"`
	// IndexLogLockWait: seconds a writer waits for an index's mutation log
	// lock. Unset 10.
	IndexLogLockWait int `koanf:"index_log_lock_wait"`
	// IndexGUIDRebuildLockWait: seconds a GUID store rebuild waits for the
	// index's lock. Unset 60.
	IndexGUIDRebuildLockWait int `koanf:"index_guid_rebuild_lock_wait"`
	// MdboxRebuildLockTTL: seconds of lease of the map lock an mdbox storage
	// rebuild holds; a held lock renews it every third. Unset 90.
	MdboxRebuildLockTTL int `koanf:"mdbox_rebuild_lock_ttl"`
	// MdboxRebuildLockWait: seconds the rebuild waits for it; above
	// MdboxRebuildLockTTL. Unset 95.
	MdboxRebuildLockWait int `koanf:"mdbox_rebuild_lock_wait"`
	// VirtualSyncLockTTL: seconds of lease of a virtual folder's sync lock; a
	// held lock renews it every third. Unset 30.
	VirtualSyncLockTTL int `koanf:"virtual_sync_lock_ttl"`
	// VirtualSyncLockWait: seconds a session waits for another session's sync
	// of the same virtual folder. Unset 10.
	VirtualSyncLockWait int `koanf:"virtual_sync_lock_wait"`
	// AutoexpungeBatch: messages a folder's expunge rule removes in one
	// commit; a folder with more goes over several. Unset 1000.
	AutoexpungeBatch int `koanf:"autoexpunge_batch"`
	// AutoexpungeRenameStampSkew: seconds a folder's rename time may lie
	// ahead of the clock and still count for its age rule; a time further
	// ahead is not trusted. 0 trusts none ahead. Unset 60.
	AutoexpungeRenameStampSkew int `koanf:"autoexpunge_rename_stamp_skew"`
	// MailDriver names the mailbox storage driver (maildir / mdbox / sdbox).
	// Canonical spelling; "mailbox" is the pre-beta alias.
	MailDriver  string `koanf:"mail_driver"`
	MaildirRoot string `koanf:"maildir_root"`
	// LockMethod is how a write to a shared file excludes another writer:
	// flock (default), fcntl or dotlock (#1840).
	LockMethod string `koanf:"storage_lock_method"`
	// LockStaleTimeout: seconds before a waiter takes an unchanged dotlock over (#1831).
	// Unset 180; 0 never.
	LockStaleTimeout int `koanf:"storage_lock_stale_timeout"`
	// MailCachePurgeDeletePercentage is the share of a folder cache's records
	// whose messages are gone that purges it: unset keeps 20, 0 never purges.
	MailCachePurgeDeletePercentage int `koanf:"mail_cache_purge_delete_percentage"`
	// MailCachePurgeContinuedPercentage is continued cache records against live
	// ones that purges the cache; unset keeps 200, 0 never purges.
	MailCachePurgeContinuedPercentage int `koanf:"mail_cache_purge_continued_percentage"`
	// MailCachePurgeMinSize is the cache file size below which nothing purges
	// it; unset keeps 32 KiB, "0" purges at any size.
	MailCachePurgeMinSize    int64  `koanf:"-"` // resolved from MailCachePurgeMinSizeRaw at load
	MailCachePurgeMinSizeRaw string `koanf:"mail_cache_purge_min_size"`
	// MailIndexIdleCacheSize is what folder index images no session uses may
	// hold together, kept for the next open; unset 64 MiB, "0" frees at once.
	MailIndexIdleCacheSize    int64  `koanf:"-"` // resolved from MailIndexIdleCacheSizeRaw at load
	MailIndexIdleCacheSizeRaw string `koanf:"mail_index_idle_cache_size"`
	// MailFsync is what reaches the disk before a delivery is acknowledged:
	// never, optimized (default, the body) or always (#1847).
	MailFsync string `koanf:"mail_fsync"`
	// MailHome is the per-user home template (%u/%n/%d/%h). Canonical
	// spelling; "mail_home_template" is the pre-beta alias.
	MailHome      string `koanf:"mail_home"`
	MailPath      string `koanf:"mail_path"`
	MailInboxPath string `koanf:"mail_inbox_path"`
	// MailIndexPath is the INDEX= template. Canonical spelling; "index_dir" is
	// the pre-beta alias.
	MailIndexPath string `koanf:"mail_index_path"`

	// Pre-beta spellings of the keys above, accepted as aliases and removed
	// after beta. Setting both spellings of one knob to different values is
	// refused at startup rather than resolved silently.
	MailboxAlias          string `koanf:"mailbox"`
	MailHomeTemplateAlias string `koanf:"mail_home_template"`
	IndexDirAlias         string `koanf:"index_dir"`

	// MaildirSyncOnSelect reconciles the maildir index against the on-disk
	// cur/ and new/ directories on every SELECT/EXAMINE so messages delivered
	// or renamed out of band (MDA, another MUA) become visible without an
	// operator rebuild. Default true. Only the maildir driver honours it;
	// index-authoritative drivers (dbox) ignore it and self-heal reactively.
	MaildirSyncOnSelect bool `koanf:"maildir_sync_on_select"`

	// DboxReactiveRebuild: a read that misses a message in sdbox or mdbox flags the
	// folder, and the next open expunges what vanished. Default true.
	DboxReactiveRebuild bool `koanf:"dbox_reactive_rebuild"`

	// MaxConcurrentWrites caps the number of concurrent box.Save() calls
	// (message body writes to disk). Tune to match storage throughput:
	// spinning disks typically benefit from 16-32, SSDs from 128-256.
	// 0 means unlimited (default for backwards compatibility).
	MaxConcurrentWrites int `koanf:"max_concurrent_writes"`
	// MdboxAltStoragePath is the mdbox cold-storage base; %u/%n/%d as in
	// mail_home, no %L. Empty disables it. Example: /mnt/cold/%d/%n
	MdboxAltStoragePathAlias string `koanf:"mdbox_alt_storage_path"`

	// MdboxRotateSize is the maximum size of a single m.<N> file before a new save
	// rolls to a fresh file. Accepts a human-readable size ("10M", "1G") or a raw
	// byte count, parsed via quota.ParseSize at wiring time. Empty or "0" uses the
	// default (10 MiB).
	MdboxRotateSize string `koanf:"mdbox_rotate_size"`
	// MdboxRotateInterval rolls the current m.<N> file once it is older than this,
	// independent of size. Accepts a duration ("30s", "5m", "1h") or a raw second
	// count. Empty or "0" disables age-based rotation (default). The cutoff is a
	// rolling window (a file lives at least this long), not a clock-boundary snap.
	MdboxRotateInterval string `koanf:"mdbox_rotate_interval"`
	// MdboxMapFormat selects the on-disk format of the per-user map index:
	// "v2" (default) or "v1". v2 is fixed-width and sorted by map_uid, so a
	// lookup is offset arithmetic over the file bytes and an open parses
	// nothing; it also records which append log it folded and how far, which is
	// what keeps a crash between writing the base and dropping the log from
	// applying a refcount delta twice. v1 is the older mailindex-backed format,
	// kept selectable because the format on disk decides whether a rolled-back
	// binary can still read the map. Changing the value converts the map on the
	// next open, in either direction, preserving every map_uid.
	MdboxMapFormat string `koanf:"mdbox_map_format"`
	// MdboxPreallocateSpace reserves each new m.<N>'s space up front via
	// fallocate() (Linux only) instead of growing it write-by-write. Default false.
	MdboxPreallocateSpace bool `koanf:"mdbox_preallocate_space"`

	// VolatileDir is the cluster-wide VOLATILEDIR template. When set,
	// the fileindex Recreate tmp file is written here (typically a
	// local tmpfs) and then copied to NFS, keeping the expensive fsync
	// off the NFS path. Supports %u/%n/%d/%h template variables.
	// Example: /run/yarilo-volatile/%d/%n
	MailVolatilePath string `koanf:"mail_volatile_path"`
	// VolatileDirAlias is the pre-beta spelling.
	VolatileDirAlias string `koanf:"volatile_dir"`

	// The log-rotation triple governs BOTH transaction logs that share the
	// mailindex mechanics - the per-folder file index and the mdbox map - as
	// one policy, the way the reference covers both from its index layer.
	//
	//	below min          never rotate
	//	between min & max  rotate once the log is older than min age
	//	above max          rotate unconditionally
	//
	// The age arm is what stops a burst of appends from rewriting the base once
	// per crossing; the max arm bounds what an open has to replay.
	//
	// MailIndexLogRotateMinSize is the size below which a log is never folded.
	// Unset leaves the built-in 32 KiB.
	MailIndexLogRotateMinSize    int64  `koanf:"-"` // resolved from MailIndexLogRotateMinSizeRaw at load
	MailIndexLogRotateMinSizeRaw string `koanf:"mail_index_log_rotate_min_size"`
	// MailIndexLogRotateMaxSize folds the log regardless of its age.
	// Default 1 MiB.
	MailIndexLogRotateMaxSize    int64  `koanf:"-"` // resolved from MailIndexLogRotateMaxSizeRaw at load
	MailIndexLogRotateMaxSizeRaw string `koanf:"mail_index_log_rotate_max_size"`
	// MailIndexLogRotateMinAge is the minimum log age in seconds before a
	// min-size fold fires. Default 60 s.
	MailIndexLogRotateMinAge int `koanf:"mail_index_log_rotate_min_age"`
	// MailIndexLog2MaxAge is how long, in seconds, a fold keeps the log it
	// folded as .log.2: the expunge history JMAP and QRESYNC answer from.
	// Default 2 days; 0 keeps none.
	MailIndexLog2MaxAge int `koanf:"mail_index_log2_max_age"`
	// MailIndexKeepIdle is how long, in seconds, a user's folder index stays
	// open in yarilo-lmtp and yarilo-quota-status after the delivery or check
	// that opened it, for the next one (#2766). Default 60; 0 closes it at once.
	MailIndexKeepIdle int `koanf:"mail_index_keep_idle"`
	// MailIndexKeepUsers caps the users whose index is kept so at once.
	MailIndexKeepUsers int `koanf:"mail_index_keep_users"`
	// MailIndexKeepFolders caps the folder indexes those users hold together:
	// each holds up to two file descriptors.
	MailIndexKeepFolders int `koanf:"mail_index_keep_folders"`
	// MailSyncWalkMemory is the memory the whole-folder walks of one process
	// may hold together: a walk weighs its folder's messages times a measured
	// cost per file, waits for room, and a folder larger than the whole budget
	// walks alone. "0" leaves walks unbounded.
	MailSyncWalkMemory    int64  `koanf:"-"` // resolved from MailSyncWalkMemoryRaw at load
	MailSyncWalkMemoryRaw string `koanf:"mail_sync_walk_memory"`

	// Pre-beta spellings of the triple above, accepted as aliases and removed
	// after beta. Setting both spellings of one knob to different values is
	// refused at startup rather than resolved silently.
	IndexLogCompactMinBytesAlias   string `koanf:"index_log_compact_min_bytes"`
	IndexLogCompactMaxBytesAlias   string `koanf:"index_log_compact_max_bytes"`
	IndexLogCompactMinAgeSecsAlias int    `koanf:"index_log_compact_min_age_secs"`

	// ControlDir is the cluster-wide CONTROL= template. When set,
	// per-folder control files (yarilo-uidlist, subscriptions) are
	// stored here instead of co-located with the mailbox data under
	// home. Supports %u/%n/%d/%h template variables.
	// Example: /var/yarilo-control/%d/%n
	MailControlPath string `koanf:"mail_control_path"`
	// ControlDirAlias is the pre-beta spelling.
	ControlDirAlias string `koanf:"control_dir"`

	// AltDir is the cluster-wide ALT= template. When set, enables
	// two-tier maildir storage: messages cold-tiered via altmove
	// live here; reads check both primary (home) and alt tiers.
	// Supports %u/%n/%d/%h template variables.
	// Example: /mnt/cold/%d/%n
	// MailAltPath is the ALT= template: the cold tier both maildir and mdbox
	// read and altmove writes to. One knob for one fact -- "alt_dir" and
	// "mdbox_alt_storage_path" named the same path per driver and are both
	// accepted as aliases, with a conflict between them refused at startup.
	MailAltPath string `koanf:"mail_alt_path"`
	// AltDirAlias / MdboxAltStoragePathAlias are the pre-beta spellings.
	AltDirAlias string `koanf:"alt_dir"`

	// MailboxListUTF8 controls on-disk folder name encoding.
	// true (default): folder names are stored as UTF-8 on the filesystem.
	// false: folder names use modified-UTF-7 (RFC 3501 §5.1.3), needed
	// only when migrating from a legacy installation that already stores
	// them in that encoding.
	MailboxListUTF8 bool `koanf:"mailbox_list_utf8"`

	// MailboxListNormalizeToNFC applies Unicode NFC normalization to folder
	// names before they are stored or compared. Enabled by default so that
	// equivalent-but-differently-composed names (e.g. from macOS HFS+) are
	// treated as the same folder.
	MailboxListNormalizeNamesToNFC bool `koanf:"mailbox_list_normalize_names_to_nfc"`
	// MailboxListNormalizeToNFCAlias is the pre-beta spelling.
	MailboxListNormalizeToNFCAlias bool `koanf:"mailbox_list_normalize_to_nfc"`

	// MailboxListValidateFSNames refuses client-supplied folder names that are
	// unsafe as paths: "." and ".." segments, adjacent separators, a leading
	// "/" or "~", and the on-disk hierarchy separator when it is not the one
	// the namespace speaks. Enabled by default. Turn it off only for a storage
	// driver that never builds a path from the name (#1069).
	MailboxListValidateFSNames bool `koanf:"mailbox_list_validate_fs_names"`

	// MailboxListRefuseLayoutSeparator refuses a folder name containing the
	// on-disk hierarchy separator when the namespace speaks a different one.
	// With namespace "/" over maildir++, "a.b" and "a/b" both land on ".a.b",
	// so one folder answers for two names.
	//
	// Off by default, and a key of its own rather than part of
	// mailbox_list_validate_fs_names, because it is retroactive against
	// ordinary names: "example.com" and "Invoices.2026" are refused, and a
	// mailbox may already hold them. Folding it in would leave such a
	// deployment only one remedy -- turning the traversal checks off too.
	//
	// Turn it on after checking that no mailbox carries such a name. On
	// maildir the check cannot be made by reading the disk: a nested "a/b"
	// and a dotted "a.b" are the same bytes there, which is the collision
	// this refuses (#1069).
	MailboxListRefuseLayoutSeparator bool `koanf:"mailbox_list_refuse_layout_separator"`

	// MailboxListStorageEscapeChar keeps a client's folder name literal when
	// the storage layout would otherwise reinterpret it. A single character;
	// empty (the default) disables escaping and changes nothing.
	//
	// With namespace separator "/" over maildir++, "Invoices.2026" is written
	// flat and read back as two levels, so the client is handed
	// "Invoices/2026" -- a mailbox it never created. With an escape character
	// the literal separator is stored as <escape><hex> and the name comes back
	// as it was written. It also makes the name portable: the same folder is
	// one mailbox on maildir and on dbox, so a format migration preserves it.
	//
	// Enabling it is NOT retroactive. A folder already on disk as
	// ".Invoices.2026" keeps reading as "Invoices/2026"; only folders created
	// afterwards are stored escaped (#1078).
	//
	// When set, it supersedes the refusals that exist because such names could
	// not be represented: a name carrying the layout separator or a reserved
	// segment is escaped and stored rather than refused.
	MailboxListStorageEscapeChar string `koanf:"mailbox_list_storage_escape_char"`

	// MailboxListReservedSegments are names a single hierarchy segment may not
	// equal, because the storage layout owns the directory: cur, new, tmp,
	// dbox-Mails and fts-flatcurve. A folder called "cur" corrupts the mailbox
	// from inside without ever leaving it, a different hazard from traversal.
	//
	// The check is retroactive -- a user who already owns such a folder loses
	// access to a folder that exists -- so it is configurable. Empty disables
	// it. Default: the layout directories.
	MailboxListReservedSegments []string `koanf:"mailbox_list_reserved_segments"`
	// MailCrypt encrypts message bodies at rest (MAILCRYPT phase).
	MailCrypt MailCryptConfig `koanf:"mail_crypt"`
	// MailTempDir holds plaintext a process must spill, such as decrypted
	// reference-format bodies; never on the mail volume.
	MailTempDir string `koanf:"mail_temp_dir"`
}

// MailCryptConfig is storage.mail_crypt.
type MailCryptConfig struct {
	// Write is off (bodies stored as given) or age (encrypted to PublicKey).
	Write string `koanf:"write"`
	// PublicKey is a file of age recipients, read only with Write: age.
	PublicKey string `koanf:"public_key"`
	// PrivateKeys is a file of age identities, one per line during a
	// rotation; read when it exists.
	PrivateKeys string `koanf:"private_keys"`
	// ReferenceKeys are PEM private keys opening reference-format bodies.
	ReferenceKeys []string `koanf:"reference_keys"`
	// ReferenceCacheSize bounds the decrypted reference bodies kept in
	// MailTempDir, summed over the process; 0 streams every one.
	ReferenceCacheSize string `koanf:"reference_cache_size"`
	// Keys is global (every body sealed to PublicKey) or folder (each folder
	// seals to its own key, MAILCRYPT §14.1).
	Keys string `koanf:"keys"`
	// KeyType is the type of the folder and user keys made: hybrid (the
	// default, post-quantum) or x25519.
	KeyType string `koanf:"key_type"`
	// UserKey says what protects a user's key, which wraps their folder keys:
	// server (ServerPublicKey wraps it), none (kept in the METADATA dict, off
	// the mail volume) or password (wrapped with a key derived from the login
	// password).
	UserKey string `koanf:"user_key"`
	// PasswordDerivations bounds the scrypt derivations a process runs at
	// once under user_key: password, 32 MiB each; the others wait. 0 sizes it
	// from the container's memory limit: a quarter of it over 32 MiB, at
	// least 1 (see PasswordDerivationLimit).
	PasswordDerivations int `koanf:"password_derivations"`
	// ServerPublicKey wraps new user keys under user_key: server; read only
	// then.
	ServerPublicKey string `koanf:"server_public_key"`
	// ServerPrivateKeys unwrap user keys, several during a rotation.
	ServerPrivateKeys string `koanf:"server_private_keys"`
	// PublicNamespace is set at load when a namespace opens a store of its
	// own (a public namespace): under user_key: password its folders' keys
	// are the server key's (owner, 2026-12-06). Not a setting.
	PublicNamespace string `koanf:"-"`
}

// TelemetryConfig is the telemetry section: health, metrics and profiling.
type TelemetryConfig struct {
	Listen           string                 `koanf:"listen"`
	LivenessWatchdog LivenessWatchdogConfig `koanf:"liveness_watchdog"`
	// PprofEnabled serves the Go runtime profilers on the telemetry port:
	// CPU, execution trace, and the allocation, goroutine, block and mutex
	// profiles. Off by default - it is a switch thrown for the duration of an
	// investigation, and the process logs a warning at every start while it is
	// on, because the failure mode is leaving it enabled and forgetting.
	//
	// What it exposes, stated plainly: stack traces, counts and the binary's
	// symbol names -- which code paths this process runs and what they cost.
	// Not the contents of anything; there is no field in the pprof format a
	// message body could appear in. The reason it is still off by default is
	// that the shape of a workload is worth something to someone, and an
	// unauthenticated diagnostic port is not the place to leave it.
	PprofEnabled bool `koanf:"telemetry_pprof_enabled"`
	// PprofBlockProfileRate samples one blocking event per this many
	// nanoseconds of blocked time (runtime.SetBlockProfileRate). 0 (default)
	// leaves block profiling off.
	//
	// It is its own key rather than part of telemetry_pprof_enabled because the
	// route and the sampling are different costs. With the route on and no rate,
	// /debug/pprof/block answers 200 with an empty profile - an answer-shaped
	// silence. With a rate, every blocking operation in the process pays. Turn
	// it on for a measurement window and off afterwards.
	PprofBlockProfileRate int `koanf:"telemetry_block_profile_rate"`
	// PprofMutexProfileFraction samples one in this many mutex contention
	// events (runtime.SetMutexProfileFraction). 0 (default) leaves it off. Same
	// reasoning as telemetry_block_profile_rate.
	PprofMutexProfileFraction int `koanf:"telemetry_mutex_profile_fraction"`
}

// LivenessWatchdogConfig tunes the timer-driven liveness self-check (#904). It
// is disabled by default: a component only opts in once it has a self-check
// worth restarting on, so a fleet without one keeps today's unconditional
// /healthz. The knobs match the guard-rails - a timeout shorter than the
// interval and a consecutive-failure threshold - so a single slow storage call
// cannot restart a busy pod.
type LivenessWatchdogConfig struct {
	Enabled bool `koanf:"liveness_watchdog_enabled"`
	// IntervalSeconds is the gap between self-checks.
	IntervalSeconds int `koanf:"liveness_watchdog_interval_seconds"`
	// TimeoutSeconds bounds one self-check; kept below the interval so a hung
	// check is counted as failed rather than stalling the next tick.
	TimeoutSeconds int `koanf:"liveness_watchdog_timeout_seconds"`
	// FailureThreshold is how many consecutive failures fail /healthz.
	FailureThreshold int `koanf:"liveness_watchdog_failure_threshold"`
	// FaultInjectionEnabled registers POST /debug/fault/deadlock, which wedges
	// the self-check gate so an operator can confirm on a live pod that the
	// watchdog trips and the container restarts. Off by default; it is a
	// deliberate self-destruct switch, safe only because it is gated here.
	FaultInjectionEnabled bool `koanf:"liveness_watchdog_fault_injection_enabled"`
}

// LogConfig is the log section.
type LogConfig struct {
	Level string `koanf:"level"`
}

// Defaults is the config before the file is read: a key the file leaves out
// keeps the value here. helm/values.yaml carries the same numbers (app/guard).
func Defaults() *Config {
	defaultTrustedNets := []string{"127.0.0.1/32", "10.0.0.0/8"}
	c := &Config{
		Mode:     "single",
		Hostname: defaultHostname(),
		General: GeneralConfig{
			SSL: SSLConfig{SSLMinProtocol: "TLS1.2"},
			HAProxy: HAProxyConfig{
				HAProxyTrustedNetworks: defaultTrustedNets,
			},
			// Trust no forwarded address until the operator names the proxies' networks.
			XClient: XClientConfig{},
		},
		Protocol: ProtocolConfig{
			JMAP: JMAPProtocolConfig{
				MaxSizeUploadRaw:     "40M",
				MaxSizeRequestRaw:    "10M",
				MaxBodyValueBytesRaw: "256K",
			},
			IMAP: IMAPProtocolConfig{
				IDSend:              "name *",
				IMAPQuota:           true,
				CompressDeflate:     true,
				CompressMemoryGuard: CompressMemoryGuardAuto,
				IMAPMetadata:        true,
				// Conventional special-use mappings.
				// Operators override via yarilo.yaml; per-user CREATE USE
				// overrides via the on-disk special_use file.
				SpecialUseDefaults: map[string]string{
					"Sent":    `\Sent`,
					"Drafts":  `\Drafts`,
					"Trash":   `\Trash`,
					"Junk":    `\Junk`,
					"Archive": `\Archive`,
				},
			},
			POP3: POP3ProtocolConfig{
				UIDLFormat:     "%u.%v",
				UIDLDuplicates: "rename",
				DeleteType:     "expunge",
			},
			Submission: SubmissionProtocolConfig{
				MaxMsgSizeRaw:      "40M",
				RecipientDelimiter: "+",
				AddReceivedHeader:  true,
				Relay: RelayConfig{
					SSL:       "no",
					SSLVerify: true,
				},
			},
			LMTP: LMTPProtocolConfig{
				LoginGreeting:      "Yarilo ready.",
				AddReceivedHeader:  true,
				AddMessageID:       true,
				HdrDeliveryAddress: "final",
				RateLimit: LMTPRateLimitConfig{
					Enabled: true,
				},
			},
		},
		Storage: StorageConfig{
			// What the code takes for an empty value, written here so the
			// defaults read as the binary behaves; the code keeps its own
			// fallback for a StorageConfig built without Defaults.
			MailDriver:                 "maildir",
			MaildirRoot:                "/var/mail/vhosts",
			AutoexpungeBatch:           1000,
			AutoexpungeRenameStampSkew: 60,
			MailHome:                   "%d/%u",
			MailFsync:                  "optimized",
			LockMethod:                 "flock",
			MdboxMapFormat:             "v2",
			MailCachePurgeMinSizeRaw:   "32k",
			MailIndexIdleCacheSizeRaw:  "64M",
			MaildirSyncOnSelect:        true,
			// Both are documented as defaulting to true and neither was
			// defaulted, so ByDriver passed false and every folder name went
			// to disk as modified-UTF-7 with no NFC normalisation -- the
			// opposite of what values.yaml promises (#1074).
			MailboxListUTF8:                true,
			MailboxListNormalizeNamesToNFC: true,
			DboxReactiveRebuild:            true,
			MailboxListValidateFSNames:     true,
			// The layout's own directories. A sandbox count over 996 maildir
			// and 2338 dbox folders found no user folder colliding with one,
			// so the default costs nothing there.
			MailboxListReservedSegments: []string{"cur", "new", "tmp", "dbox-Mails", "fts-flatcurve"},
			MailCrypt: MailCryptConfig{
				Write:               "off",
				PublicKey:           "/etc/yarilo/mail-crypt/public",
				PrivateKeys:         "/etc/yarilo/mail-crypt/private",
				ReferenceCacheSize:  "256M",
				Keys:                "global",
				KeyType:             "hybrid",
				UserKey:             "server",
				ServerPublicKey:     "/etc/yarilo/mail-crypt-server/public",
				ServerPrivateKeys:   "/etc/yarilo/mail-crypt-server/private",
				PasswordDerivations: 0,
			},
			MailTempDir: "/tmp/yarilo-mail",
		},
		InternalTLS: InternalTLSConfig{
			Enabled: true,
			Cert:    "/etc/yarilo/tls/tls.crt",
			Key:     "/etc/yarilo/tls/tls.key",
			CA:      "/etc/yarilo/tls/ca.crt",
		},
		WardenService: WardenServiceConfig{
			Listen:        "127.0.0.1:9101",
			SocketMode:    "0660",
			StateBackend:  "memory",
			KeyPrefix:     "yarilo:warden:",
			ChannelPrefix: "yarilo:warden:events:",
			Shutdown:      ShutdownConfig{},
		},
		AuthService: AuthServiceConfig{
			Listen:             "127.0.0.1:9100",
			SocketMode:         "0660",
			MasterSocketMode:   "0660",
			MasterSessionUsers: []string{"yarilo"},
			Shutdown:           ShutdownConfig{},
		},
		Auth: AuthConfig{
			// MasterUsers is opt-in (Enabled defaults to false).
			// Separator stays inert until Enabled is flipped
			// explicitly.
			MasterUsers: MasterUsersConfig{
				Separator: "*",
			},
			// 2s for client-visible failures, 2000ms for internal.
			// Cache off by default - operators opt in by setting
			// auth.cache.cache_size>0. TTLs are 30m to keep
			// password-change / user-delete staleness windows
			// tight in environments without explicit cache
			// flushes from user-management tooling.
			Cache: AuthCacheConfig{},
			Token: AuthTokenConfig{
				Backend:   "memory",
				KeyPrefix: "yarilo:authtoken:",
			},
			Policy: AuthPolicyConfig{
				HashMech:    "sha256",
				CheckBefore: true,
				CheckAfter:  true,
				ReportAfter: true,
				RequestAttributes: map[string]string{
					"login":      "%{requested_username}",
					"pwhash":     "%{hashed_password}",
					"remote":     "%{remote_ip}",
					"device_id":  "%{client_id}",
					"protocol":   "%{protocol}",
					"session_id": "%{session}",
					"fail_type":  "%{fail_type}",
				},
			},
		},
		DirectorService: DirectorServiceConfig{
			Listen:                "127.0.0.1:9102",
			Shutdown:              ShutdownConfig{},
			UsernameHashLowercase: true,
			AssignmentPolicy:      "hash",
			API: DirectorAPIConfig{
				Listen: "127.0.0.1:9103",
				// No default IP restriction - service/pod CIDRs differ per
				// cluster/CNI, so a hardcoded guess here (kubeadm's
				// 10.96.0.0/12 + 10.244.0.0/16 was tried and silently
				// 403'd every request on clusters using different ranges,
				// #759) is either wrong out of the box or requires knowing
				// the cluster's CIDRs before the config even works. The
				// auto-generated bearer token is the real security
				// boundary; allowed_nets is opt-in defense-in-depth once
				// an operator knows their actual CIDRs.
				AllowedNets: nil,
			},
		},
		QuotaStatus: QuotaStatusConfig{Listen: "127.0.0.1:12340", RecipientDelimiter: "+", Nouser: "REJECT Unknown user",
			Success: "OK", Overquota: "554 5.2.2 %{error}"},
		Quota: QuotaConfig{
			Name:            "User quota",
			ExceededMessage: "Quota exceeded (mailbox for user is full)",
			Grace:           "10M",
		},
		FTS: FTSConfig{
			// FTS data is derived and write-heavy; mail is neither. Keeping
			// them apart by default is the placement that suits both, and
			// %h/fts is where an operator looks for it.
			IndexRoot:                  "posix:prefix=%h/fts/",
			Mode:                       "remote",
			Listen:                     "127.0.0.1:9106",
			PrefetchMaxBytesRaw:        "32M",
			SearchAddMissing:           "body-search-only",
			SearchReadFallback:         true,
			Search:                     true,
			Languages:                  []string{"en"},
			LanguageFilters:            []string{"lowercase", "stopwords", "snowball"},
			LanguageTokenizerAlgorithm: "simple",

			FlatcurvePrefixSearch: "yes",

			DecoderDriver: "none",
		},
		SASLLogin: SASLLoginConfig{
			Listen: "127.0.0.1:12345",
		},
		BackendAPI: BackendAPIConfig{
			Listen: "127.0.0.1:9105",
		},
		LocksService: LocksServiceConfig{
			SocketMode:    "0660",
			KeyPrefix:     "yarilo:locks:",
			ChannelPrefix: "yarilo:events:",
		},
		Telemetry: TelemetryConfig{
			Listen:       ":8080",
			PprofEnabled: false,
			LivenessWatchdog: LivenessWatchdogConfig{
				Enabled: false,
			},
		},
		Log: LogConfig{Level: "info"},
		Sieve: SieveConfig{
			DefaultName:            "yarilo",
			ScriptsDriver:          "fs",
			DuplicateDriver:        "file",
			DuplicateFile:          ".yarilo.sieve-duplicate",
			VacationEnabled:        true,
			VacationCheckRecipient: true,
			ReportUserAgent:        "yarilo",
			SubmissionSSL:          "no",
			SubmissionSSLVerify:    true,
			PipeBinDir:             "/usr/lib/yarilo/sieve-pipe",
			PipeSocketDir:          "sieve-pipe",
			PipeInputEOL:           "crlf",
			FilterBinDir:           "/usr/lib/yarilo/sieve-filter",
			FilterSocketDir:        "sieve-filter",
			FilterInputEOL:         "crlf",
			ExecuteBinDir:          "/usr/lib/yarilo/sieve-execute",
			ExecuteSocketDir:       "sieve-execute",
			ExecuteInputEOL:        "crlf",
		},
	}
	c.Threading.Enabled = true
	c.Threading.ThreadingCacheIdle = 300
	setLockTimeDefaults(c)
	c.Threading.ThreadingTailSizeRaw = "128k"
	c.Threading.ThreadingMaxThread = 1000
	c.Storage.LockStaleTimeout = 180
	c.Storage.MailCachePurgeDeletePercentage = 20
	c.Storage.MailCachePurgeContinuedPercentage = 200
	c.Storage.MailIndexLogRotateMinAge = 60
	c.Storage.MailIndexLog2MaxAge = 2 * 24 * 3600
	c.Storage.MailIndexKeepIdle = 60
	// Measured on the stand (docs-internal#358): a kept folder holds about
	// 10 KB of live heap, so the folders cap is what bounds the memory: 2048
	// is about 20 MB over the 22-32 MB a delivery round leaves anyway. A cap
	// of users below the users mailed within keep_idle reopens every folder.
	c.Storage.MailIndexKeepUsers = 256
	c.Storage.MailIndexKeepFolders = 2048
	c.Storage.MailSyncWalkMemoryRaw = "64M"
	c.AuthService.StartupWaitSeconds = 30
	c.LocksClient.StartupWaitSeconds = 30
	c.AuthClient.PoolSize = 4
	c.AuthClient.PoolIdleTimeoutSecs = 300
	c.AuthClient.VerifyTimeout = 5
	c.AuthClient.RequestTimeout = 30
	c.AuthClient.MasterLookupTimeout = 5
	c.AuthClient.DialTimeout = 5
	c.AuthClient.WriteTimeout = 5
	c.AuthClient.KeepAliveIdle = 15
	c.AuthClient.KeepAliveInterval = 15
	c.AuthClient.KeepAliveCount = 4
	c.AuthClient.ReconnectBackoffMinMs = 200
	c.AuthClient.ReconnectBackoffMaxMs = 5000
	c.AuthClient.StartupBackoffMinMs = 100
	c.AuthClient.StartupBackoffMaxMs = 3200
	c.AuthClient.PoolProbeAfterSecs = 75
	c.AuthClient.PoolCloseWaitMs = 1000
	c.Login.TransientRetries = 3
	c.Login.TransientRetryBackoffMs = 150
	c.Login.TransientReloginCap = 3
	c.Login.LookupHoldMax = 20
	c.Login.LookupHoldBackoffMs = 150
	c.Login.SessionSyncInterval = 30
	c.Login.SessionGracePeriod = 30
	c.InternalTLS.SessionCacheSize = 64
	c.AuthService.Shutdown.SessionGracePeriod = 30
	c.WardenService.Shutdown.SessionGracePeriod = 30
	c.LocksService.Shutdown.SessionGracePeriod = 5
	c.DirectorService.Shutdown.SessionGracePeriod = 30
	c.DirectorService.WriteTimeout = 10
	c.DirectorService.AntiEntropyInterval = 3
	c.DirectorService.TombstoneTTL = 600
	c.DirectorService.UserKickDelay = 2
	c.DirectorService.MaxParallelKicks = 100
	c.DirectorService.MaxParallelMoves = 5
	c.DirectorService.BackendExpire = 30
	c.DirectorService.BackendUnreachableReporters = 2
	c.DirectorService.BackendUnreachableWindow = 5
	c.DirectorService.MinMembers = 3
	c.DirectorService.SeedPollInterval = 2
	c.DirectorService.UserKillConfirmGrace = 1
	c.DirectorService.DomainRebalanceCooldown = 600
	c.DirectorService.DomainRebalanceMinSessions = 50
	c.General.Limits.MaxUserIPConnections = 10
	c.Protocol.IMAP.IdleNotifyInterval = 120
	c.Protocol.IMAP.MaxLineLength = 65536
	c.Protocol.JMAP.MaxCallsInRequest = 16
	c.Protocol.JMAP.MaxObjectsInGet = 500
	c.Protocol.JMAP.MaxObjectsInSet = 500
	c.Protocol.JMAP.QueryMaxLimit = 256
	c.Protocol.JMAP.MaxQueryFolders = 64
	c.Protocol.JMAP.SnippetMaxChars = 256
	c.Protocol.JMAP.UploadTTL = 3600
	c.Protocol.JMAP.SubmissionTTLSeconds = 86400
	c.Protocol.ManageSieve.MaxInvalidCommands = 3
	c.Sieve.MaxScriptSize = 65536
	c.Sieve.MaxRedirects = 32
	c.Sieve.SendRateLimit = 0
	c.Sieve.RedirectDuplicatePeriod = 43200
	c.Sieve.FromEnvelopeRecipient = false
	c.Sieve.MaxActions = 32
	c.Sieve.DuplicateMaxPeriod = 604800
	c.Sieve.VacationMinPeriod = 86400
	c.Sieve.VacationMaxPeriod = 5184000
	c.Sieve.VacationDefaultPeriod = 604800
	c.ACL.CacheTTL = 30
	c.Auth.FailureDelaySeconds = 2
	c.Auth.InternalFailureDelayMs = 2000
	c.Auth.Cache.TTLSeconds = 1800
	c.Auth.Cache.NegativeTTLSeconds = 0
	c.Auth.Cache.OutageTTLSeconds = 1800
	c.Auth.Cache.BackendLookupTimeout = 3
	c.Auth.Cache.BackendUnreachableHold = 5
	c.Auth.Cache.RedisOpTimeoutMs = 500
	c.Auth.Cache.Driver = "memory"
	c.Auth.Cache.KeyPrefix = "yarilo:authcache:"
	c.Quota.CloneFlushDelay = 10
	c.QuotaStatus.AliasMaxHops = 5
	c.FTS.FlatcurveMinTermSize = 2
	c.FTS.FlatcurveOptimizeLimit = 10
	c.FTS.FlatcurveRotateCount = 5000
	c.FTS.FlatcurveRotateTimeMsecs = 5000
	c.FTS.HandleIdleTimeoutSecs = 300
	c.FTS.SearchFirstIndexGraceSecs = 10
	c.FTS.DetectionMinRunes = 10
	c.BackendRegister.Vhosts = 100
	c.General.HAProxy.Timeout = 3
	c.General.StartupDialRetries = 3
	c.General.RepeatErrorLogEvery = 60
	c.General.ShutdownTimeout = 10
	c.JMAPLoginService.HTTPReadHeaderTimeout = 10
	c.JMAPLoginService.HTTPTimeout = 60
	c.JMAPLoginService.HTTPIdleTimeout = 120
	c.JMAPLoginService.BackendIdleConnTimeout = 90
	c.JMAPLoginService.BackendResponseHeaderTimeout = 50
	c.JMAPLoginService.BackendIdleConns = 32
	c.JMAPLoginService.BackendRetryWindow = 45
	c.JMAPLoginService.BackendDialTimeout = 5
	c.JMAPLoginService.BackendUserTimeout = 20
	c.JMAPLoginService.PushBackendPing = 10
	c.JMAPLoginService.PushBackendSilence = 25
	c.JMAPLoginService.PushReconnectWindow = 120
	c.JMAPLoginService.ShutdownPollMs = 20
	c.JMAPLoginService.KickRetryMs = 2000
	c.JMAPLoginService.CORSMaxAge = 86400
	c.SASLLogin.HAProxyTimeout = 3
	c.ManageSieveLoginService.HAProxyTimeout = 3
	c.Protocol.JMAP.MaxConcurrentRequests = 10
	c.Protocol.LMTP.ReadTimeout = 300
	c.Protocol.LMTP.UserdbLookupTimeout = 5
	c.Protocol.LMTP.RateCounterTimeout = 2
	c.Protocol.Submission.ClientIdleTimeout = 300
	c.Protocol.Submission.WriteTimeout = 300
	c.Protocol.LMTP.WriteTimeout = 300
	c.Protocol.LMTP.Proxy.ProxyTimeout = 125
	c.Protocol.LMTP.RateLimit.PerRecipientBurst = 100
	c.Protocol.LMTP.RateLimit.PerRecipientWindowSeconds = 60
	c.Protocol.Submission.MaxLineLength = 4096
	c.Protocol.Submission.Relay.Port = 25
	c.Protocol.Submission.Relay.ConnectTimeout = 30
	c.Protocol.Submission.Relay.CommandTimeout = 300
	c.Protocol.ManageSieve.MaxLineLength = 65536
	c.Protocol.ManageSieve.SessionSurvival.Enabled = true
	c.Protocol.POP3.SessionSurvival.Enabled = true
	c.Protocol.POP3.ResumeStateMaxSize = 64 << 10
	c.Protocol.POP3.IdleTimeout = 600
	c.Protocol.POP3.MaxBadCommands = 20
	c.Sieve.SubmissionTimeout = 30
	c.Sieve.PipeExecTimeout = 10
	c.Sieve.FilterExecTimeout = 10
	c.Sieve.ExecuteExecTimeout = 10
	c.Auth.MaxAttempts = 3
	c.Auth.UsernameFormat = "%Lu"
	c.Auth.Policy.TimeoutMs = 5000
	c.Auth.Token.TTLSeconds = 60
	c.Login.LoginProxyTimeout = 30
	c.Login.LoginGreetingTimeout = 10
	c.Login.BackendResumeWindow = 120
	c.Login.BackendLeaveWait = 5
	c.Login.BackendUserTimeout = 20
	c.Login.ResumeHeldCommands = 32
	c.Login.PreAuthTimeout = 60
	c.Login.AuthHandshakePollMs = 200
	c.Login.ClientGoneGrace = 5
	c.Login.DirectorLookupTimeout = 10
	c.Login.DirectorReconnectBackoffMin = 2
	c.Login.DirectorReconnectBackoffMax = 60
	c.Login.KickReconnectDelayMs = 1000
	c.Login.PreambleReadTimeout = 5
	c.Login.BackendReroutes = 1
	c.Login.CompressGuardRefreshMs = 1000
	c.Login.CompressQuietMs = 20
	c.Login.CompressMemoryShare = 0.8
	c.AuthService.SASLExchangeTTL = 30
	c.AuthService.StartupRetryDelayMs = 1000
	c.AuthService.DialCheckTimeout = 5
	c.AuthService.MaxConcurrentRequests = 256
	c.Protocol.IMAP.SharedACLLookupTimeout = 10
	c.Protocol.IMAP.SessionSurvival.Enabled = true
	c.Protocol.IMAP.ResumeStateMaxSize = 64 << 10
	c.DirectorService.PingInterval = 30
	c.DirectorService.PingTimeout = 10
	c.DirectorService.SeedPollIdleInterval = 2
	c.DirectorService.JoinReadyWait = 15
	c.DirectorService.UserExpire = 900
	c.DirectorService.UserKillTimeout = 15
	c.DirectorService.DomainExpire = 900
	c.DirectorService.DomainRebalanceInterval = 60
	c.DirectorService.FlushProgramTimeoutSeconds = 10
	c.DirectorService.BackendSyncCooldown = 10
	c.DirectorService.BackendTombTTL = 300
	c.DirectorService.FlushWaitDelay = 2
	c.DirectorService.KickBatchPauseMs = 100
	c.DirectorService.PeerReconnectBackoffMin = 2
	c.DirectorService.PeerReconnectBackoffMax = 30
	c.DirectorService.PeerReconnectFirstWaitMs = 500
	c.DirectorService.LeaveFlushMs = 500
	c.DirectorService.PeerDialTimeout = 10
	c.DirectorService.DialBackTimeout = 3
	c.DirectorService.PeerFetchTimeout = 3
	c.DirectorService.PeerReadDeadline = 10
	c.DirectorService.PeerWriteDeadline = 5
	c.DirectorService.PeerQuitWriteDeadline = 2
	c.DirectorService.TickMs = 1000
	c.DirectorService.UserKillTickMinMs = 100
	c.DirectorService.PeerProbeTimeoutMs = 2000
	c.DirectorService.PeerDialAttempts = 3
	c.DirectorService.PeerProbeAttempts = 3
	c.DirectorService.BackendSyncMismatchTicks = 2
	c.DirectorService.RingSeenWindow = 4096
	c.DirectorService.DomainAssignAttempts = 3
	c.DirectorService.BackendDefaultVhosts = 100
	c.Master = MasterConfig{
		Components:     []string{"locks", "auth", "warden", "dict", "imap", "pop3", "lmtp", "submission", "managesieve", "imap-login", "pop3-login", "lmtp-login", "submission-login", "managesieve-login"},
		LibexecDir:     "/usr/local/libexec/yarilo",
		RunDir:         "/var/run/yarilo",
		EnvDir:         "/usr/local/etc/yarilo",
		LogPath:        "/var/log/yarilo",
		SyslogFacility: "mail",
		StopTimeout:    60,
		User:           "yarilo",
		AuthUser:       "yarilo",
		LoginUser:      "yarilo",
		DeliveryUser:   "yarilo",
		LogUser:        "yarilo",
		TelemetryPort:  18079,
	}
	c.DictService.DictMaxConns = 8
	c.DictService.SocketMode = "0660"
	c.LocksClient.WaitPoolSize = 64
	c.LocksClient.WaitDeadlineMargin = 5
	c.LocksClient.DialTimeoutSeconds = 10
	c.WardenService.Conns = 4
	c.WardenService.EventQueueSize = 4096
	c.WardenService.RedisOpTimeout = 3
	c.WardenService.RedisProbeTimeout = 2
	c.WardenService.RedisScanCount = 256
	c.WardenService.SessionTTL = 90
	c.WardenService.SweepInterval = 15
	c.WardenService.SubscriberOutbox = 64
	c.WardenService.ClientDialTimeout = 5
	c.WardenService.ClientAttempts = 2
	c.Auth.Penalty.Delays = []int{2, 4, 8, 15}
	c.Quota.StoragePercentage = 100
	c.Quota.MessagePercentage = 100
	c.Quota.WarningExecTimeout = 10
	c.FTS.MaxConns = 4
	c.FTS.DialTimeoutSeconds = 10
	c.FTS.PrefetchDepth = 1
	c.FTS.IndexWorkers = 1
	c.FTS.CommitLimit = 500
	c.FTS.SearchTimeoutSecs = 30
	c.FTS.SearchPollIntervalMs = 250
	c.FTS.SearchStallTimeoutMs = 2000
	c.FTS.IndexBusyRetries = 6
	c.FTS.IndexBusyRetryDelayMs = 500
	c.FTS.IndexBusyRetryMaxDelay = 30
	c.FTS.IndexDBLockAttempts = 3
	c.FTS.IndexDBLockRetryDelayMs = 200
	c.FTS.IndexReconcileAfterMs = 5000
	c.FTS.IndexWriteIdleMs = 1000
	c.FTS.DecoderTimeoutSecs = 30
	c.FTS.DecoderMaxAttempts = 2
	c.FTS.FlatcurveCommitLimit = 500
	c.FTS.LanguageTokenMaxLen = 30
	c.FTS.LanguageAddressMaxLen = 250
	c.BackendRegister.RegisterInterval = 10
	c.BackendRegister.ReadinessTouchInterval = 5
	c.BackendRegister.ReadinessStaleAfter = 15
	c.BackendRegister.ReconnectBackoffMinMs = 1000
	c.BackendRegister.ReconnectBackoffMaxMs = 30000
	c.BackendRegister.DialTimeoutMs = 10000
	c.BackendRegister.BackoffResetIntervals = 2
	c.BackendRegister.LeaveFlushMs = 300
	c.Telemetry.LivenessWatchdog.IntervalSeconds = 10
	c.Telemetry.LivenessWatchdog.TimeoutSeconds = 5
	c.Telemetry.LivenessWatchdog.FailureThreshold = 3
	c.Protocol.LMTP.UserConcurrencyLimit = 10
	c.Protocol.JMAP.PushPoll = 60
	c.Protocol.JMAP.SessionSurvival.Enabled = true
	c.Protocol.JMAP.WebSocketTimeout = 1800
	c.Protocol.JMAP.WebSocketTicketTTL = 60
	c.Protocol.JMAP.LimitRetryAfter = 10
	for _, sh := range []*ShutdownConfig{&c.AuthService.Shutdown, &c.WardenService.Shutdown,
		&c.DirectorService.Shutdown, &c.LocksService.Shutdown} {
		sh.KillTimeout = 5
	}
	c.Auth.Policy.HashTruncateBits = 12
	c.Sieve.SpamMaxValue = 10
	c.Sieve.VirusMaxValue = 5
	c.Storage.MdboxRotateSize = "10M"
	c.Storage.MailIndexLogRotateMinSizeRaw = "32k"
	c.Storage.MailIndexLogRotateMaxSizeRaw = "1M"
	c.FTS.DetectionSampleBytesRaw = "1k"
	return c
}

// Load reads the YAML config file at path and applies defaults.
func Load(path string) (*Config, error) {
	k := koanf.New(".")
	if err := k.Load(file.Provider(path), yaml.Parser()); err != nil {
		return nil, err
	}
	cfg := Defaults()
	if err := k.Unmarshal("", cfg); err != nil {
		return nil, err
	}
	for _, set := range [][]aliasedKey{
		storageAliases(cfg), generalAliases(cfg), aclAliases(cfg), authAliases(cfg),
		serviceSSLAliases(cfg), protocolAliases(cfg), sieveAliases(cfg),
	} {
		if err := applyAliases(k, set); err != nil {
			return nil, err
		}
	}
	listEntryDefaults(k, cfg)
	if err := refuseRemovedKeys(k, removedKeys()); err != nil {
		return nil, err
	}
	if err := refuseUnknownKeys(unknownKeys(k), cfg.ConfigSchemaVersion); err != nil {
		return nil, err
	}
	warnRetiredKeys(k, retiredKeys())
	warnChartSkew(cfg.ChartVersion)
	warnConfigSchemaSkew(k, cfg.ConfigSchemaVersion, cfg.ChartVersion)
	warnXClientUntrusted(cfg)
	resolveManageSieveHAProxyKeys(k, cfg)
	if err := refuseInvertedPairs(cfg); err != nil {
		return nil, err
	}
	if err := checkSSLRequired(cfg); err != nil {
		return nil, err
	}
	expandEnv(cfg)
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	// Every lock of the process takes its lease and wait from here on.
	locktimes.Set(cfg.LockTimes())
	return cfg, nil
}

// resolveSize parses a human-readable size field (a bare integer in bytes, or a
// 1024-based K/M/G/T suffix via quota.ParseSize) to bytes. A non-empty value
// that parses to 0 is malformed and returns an error so startup fails loudly
// rather than silently disabling the field. name is the dotted config path, used
// only in the error.
func resolveSize(name, raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	n := quota.ParseSize(raw)
	if n == 0 && raw != "" && raw != "0" {
		return 0, fmt.Errorf("config: %s: invalid size %q (use bytes or a K/M/G/T suffix, e.g. 100M)", name, raw)
	}
	return n, nil
}

// validateSQLQueryVars refuses a query naming a variable its request never
// carries, or one that does not exist: either would bind as empty (#2227).
func validateSQLQueryVars(a AuthConfig) error {
	check := func(section string, entries []PassdbEntry) error {
		for i, e := range entries {
			switch strings.ToLower(e.Driver) {
			case "sqlite", "mysql", "postgres":
			default:
				continue
			}
			for _, q := range []struct {
				kind  sqlvars.Kind
				query string
			}{{sqlvars.Password, e.PasswordQuery}, {sqlvars.User, e.UserQuery}, {sqlvars.Iterate, e.IterateQuery}} {
				if err := sqlvars.Check(q.kind, q.query); err != nil {
					return fmt.Errorf("config: %s.%d: %w", section, i, err)
				}
			}
		}
		return nil
	}
	if err := check("auth.passdb", a.Passdb); err != nil {
		return err
	}
	return check("auth.master_users.masterdb", a.MasterUsers.Masterdb)
}

// validateMailDriver refuses a driver nothing implements: the storage layer
// falls back to maildir, so a typo would be mail on disk in another format.
func validateMailDriver(driver string) error {
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "", "maildir", "mdbox", "sdbox", "dbox", "virtual":
		return nil
	}
	return fmt.Errorf("config: storage.mail_driver %q is not a driver this build has: maildir, mdbox, sdbox (dbox), virtual", driver)
}

func (cfg *Config) validate() error {
	if err := checkMinTLS(cfg); err != nil {
		return err
	}
	if err := checkNumbers(cfg); err != nil {
		return err
	}
	if err := validateWelcome(cfg); err != nil {
		return err
	}
	if err := validateSQLQueryVars(cfg.Auth); err != nil {
		return err
	}
	if err := validateOAuth2(cfg.Auth.OAuth2); err != nil {
		return err
	}
	if err := foldNamespaceLocations(cfg.Namespaces); err != nil {
		return err
	}
	if cfg.Storage.AutoexpungeRenameStampSkew < 0 {
		return fmt.Errorf("config: storage.autoexpunge_rename_stamp_skew %d is below 0: it is how many seconds a folder's rename time may lie ahead of the clock",
			cfg.Storage.AutoexpungeRenameStampSkew)
	}
	if err := validateMailDriver(cfg.Storage.MailDriver); err != nil {
		return err
	}
	if err := validateStorageEscapeChar(cfg.Storage.MailboxListStorageEscapeChar); err != nil {
		return err
	}
	if err := validateIndexKeep(cfg.Storage); err != nil {
		return err
	}
	if err := ValidateNamespaceTypes(cfg.Namespaces); err != nil {
		return err
	}
	if err := validateSharedNamespacesNeedACL(cfg.Namespaces, cfg.ACL.Enabled); err != nil {
		return err
	}
	if err := cfg.foldSpecialUse(); err != nil {
		return err
	}
	if cfg.Protocol.LMTP.LDAMailboxAutosubscribe && !cfg.Protocol.LMTP.LDAMailboxAutocreate {
		return fmt.Errorf("config: lda_mailbox_autosubscribe subscribes what lda_mailbox_autocreate makes; " +
			"it does nothing with lda_mailbox_autocreate off")
	}
	if err := ValidateFTSIndexRoot(cfg.FTS.IndexRoot); err != nil {
		return err
	}
	if err := ValidatePathTemplates(&cfg.Storage); err != nil {
		return err
	}
	if _, ok := NormalizeFTSStorageType(cfg.FTS.StorageType); !ok {
		return fmt.Errorf("config: fts_storage_type %q is not a storage type; valid values are local and nfs",
			cfg.FTS.StorageType)
	}
	if name := cfg.ACL.SharedDict; name != "" {
		if _, ok := cfg.Dicts[name]; !ok {
			return fmt.Errorf("config: acl_sharing_map names dict %q, which is not in the dicts section; "+
				"a misspelt name would silently disable owner discovery", name)
		}
	}
	if err := validateDictPrefixes(cfg.Dicts); err != nil {
		return err
	}
	if err := validateRedisSentinels(cfg); err != nil {
		return err
	}
	if _, err := userfmt.Format(cfg.Auth.UsernameFormat, "user@example.com"); err != nil {
		return fmt.Errorf("config: auth.auth_username_format: %w", err)
	}
	for key, mode := range map[string]string{
		"auth_service.socket_mode":        cfg.AuthService.SocketMode,
		"auth_service.master_socket_mode": cfg.AuthService.MasterSocketMode,
		"warden_service.socket_mode":      cfg.WardenService.SocketMode,
		"locks_service.socket_mode":       cfg.LocksService.SocketMode,
		"dict_service.socket_mode":        cfg.DictService.SocketMode,
	} {
		if _, err := sockaddr.ParseMode(mode); err != nil {
			return fmt.Errorf("config: %s: %w", key, err)
		}
	}
	if cfg.InternalTLS.Enabled {
		if cfg.InternalTLS.Cert == "" || cfg.InternalTLS.Key == "" || cfg.InternalTLS.CA == "" {
			return fmt.Errorf("config: internal_tls.enabled is true but cert/key/ca are not set")
		}
	}
	// A 0 value silently disables the per-user concurrency guard,
	// which is a multi-tenant footgun. Force operators to pick:
	// leave default (10), set a positive integer, or -1 for
	// "unlimited".
	if cfg.Services.LMTP.Active() && cfg.Protocol.LMTP.UserConcurrencyLimit == 0 {
		return fmt.Errorf(`config: lmtp.user_concurrency_limit must not be 0 (did you mean "unlimited" via -1?)`)
	}
	// Resolve every human-readable size field to bytes once (quota.ParseSize is
	// the shared K/M/G/T parser, same as mdbox_rotate_size / quota_mail_size), so
	// consumers read a plain int64. A non-empty value that parses to 0 is a
	// malformed size - fail startup loudly rather than silently disabling it.
	var serr error
	resolve := func(name, raw string, dst *int64) {
		if serr != nil {
			return
		}
		n, err := resolveSize(name, raw)
		if err != nil {
			serr = err
			return
		}
		*dst = n
	}
	resolve("auth.cache.cache_size", cfg.Auth.Cache.CacheSize, &cfg.Auth.Cache.cacheSizeBytes)
	resolve("submission.max_message_size", cfg.Protocol.Submission.MaxMsgSizeRaw, &cfg.Protocol.Submission.MaxMsgSize)
	resolve("fts.fts_message_max_size", cfg.FTS.MessageMaxSizeRaw, &cfg.FTS.MessageMaxSize)
	resolve("fts.fts_decoder_max_size", cfg.FTS.DecoderMaxSizeRaw, &cfg.FTS.DecoderMaxSize)
	resolve("fts.fts_prefetch_max_bytes", cfg.FTS.PrefetchMaxBytesRaw, &cfg.FTS.PrefetchMaxBytes)
	resolve("storage.mail_index_log_rotate_min_size", cfg.Storage.MailIndexLogRotateMinSizeRaw, &cfg.Storage.MailIndexLogRotateMinSize)
	resolve("storage.mail_index_log_rotate_max_size", cfg.Storage.MailIndexLogRotateMaxSizeRaw, &cfg.Storage.MailIndexLogRotateMaxSize)
	resolve("storage.mail_sync_walk_memory", cfg.Storage.MailSyncWalkMemoryRaw, &cfg.Storage.MailSyncWalkMemory)
	resolve("storage.mail_cache_purge_min_size", cfg.Storage.MailCachePurgeMinSizeRaw, &cfg.Storage.MailCachePurgeMinSize)
	resolve("threading.threading_tail_size", cfg.Threading.ThreadingTailSizeRaw, &cfg.Threading.ThreadingTailSize)
	resolve("storage.mail_index_idle_cache_size", cfg.Storage.MailIndexIdleCacheSizeRaw, &cfg.Storage.MailIndexIdleCacheSize)
	resolve("protocol.jmap.jmap_max_size_upload", cfg.Protocol.JMAP.MaxSizeUploadRaw, &cfg.Protocol.JMAP.MaxSizeUpload)
	resolve("protocol.jmap.jmap_max_size_request", cfg.Protocol.JMAP.MaxSizeRequestRaw, &cfg.Protocol.JMAP.MaxSizeRequest)
	resolve("protocol.jmap.jmap_max_body_value_bytes", cfg.Protocol.JMAP.MaxBodyValueBytesRaw, &cfg.Protocol.JMAP.MaxBodyValueBytes)
	if serr != nil {
		return serr
	}
	// fts_detection_sample_bytes is an int (small sample cap), resolved separately.
	dsb, err := resolveSize("fts.fts_detection_sample_bytes", cfg.FTS.DetectionSampleBytesRaw)
	if err != nil {
		return err
	}
	cfg.FTS.DetectionSampleBytes = int(dsb)
	// A typo in a durability or an exclusion setting must refuse the start, not
	// be replaced by a default nobody asked for (#1847).
	if _, err := mailbox.ParseFsyncMode(cfg.Storage.MailFsync); err != nil {
		return fmt.Errorf("config: storage.mail_fsync: %w", err)
	}
	if _, err := filelock.Parse(cfg.Storage.LockMethod); err != nil {
		return fmt.Errorf("config: storage.storage_lock_method: %w", err)
	}
	for _, ns := range cfg.Namespaces {
		if mailbox.StoreKindOf(ns.Type, ns.Prefix) == mailbox.SharedByAll {
			cfg.Storage.MailCrypt.PublicNamespace = ns.Prefix
			break
		}
	}
	if err := checkMailCrypt(cfg.Storage); err != nil {
		return err
	}
	if err := checkUserKeyStore(cfg); err != nil {
		return err
	}
	if err := checkPasswordMode(cfg); err != nil {
		return err
	}
	if err := checkMechanisms(cfg); err != nil {
		return err
	}
	if err := checkIMAPMetadata(cfg); err != nil {
		return err
	}
	switch cfg.Protocol.IMAP.CompressMemoryGuard {
	case CompressMemoryGuardAuto, CompressMemoryGuardDisabled:
	default:
		return fmt.Errorf("config: protocol.imap.compress_memory_guard: %q is neither %q nor %q",
			cfg.Protocol.IMAP.CompressMemoryGuard, CompressMemoryGuardAuto, CompressMemoryGuardDisabled)
	}
	if p := cfg.Storage.MailCachePurgeDeletePercentage; p > 100 {
		return fmt.Errorf("config: storage.mail_cache_purge_delete_percentage: %d is more than every message", p)
	}
	return nil
}

// ResolveSSL merges general.ssl with a per-service SSL override (service wins per field).
func (cfg *Config) ResolveSSL(svc *ServiceConfig) SSLConfig {
	merged := cfg.General.SSL
	if svc.SSL == nil {
		return merged
	}
	if svc.SSL.SSLServerCert != "" {
		merged.SSLServerCert = svc.SSL.SSLServerCert
	}
	if svc.SSL.SSLServerKey != "" {
		merged.SSLServerKey = svc.SSL.SSLServerKey
	}
	if svc.SSL.SSLServerAltCert != "" {
		merged.SSLServerAltCert = svc.SSL.SSLServerAltCert
	}
	if svc.SSL.SSLServerAltKey != "" {
		merged.SSLServerAltKey = svc.SSL.SSLServerAltKey
	}
	if svc.SSL.SSLMinProtocol != "" {
		merged.SSLMinProtocol = svc.SSL.SSLMinProtocol
	}
	return merged
}

// BuildTLSConfig constructs a *tls.Config from an SSLConfig.
func BuildTLSConfig(ssl SSLConfig) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(ssl.SSLServerCert, ssl.SSLServerKey)
	if err != nil {
		return nil, fmt.Errorf("tls: load cert %q: %w", ssl.SSLServerCert, err)
	}
	certs := []tls.Certificate{cert}
	if ssl.SSLServerAltCert != "" && ssl.SSLServerAltKey != "" {
		alt, err := tls.LoadX509KeyPair(ssl.SSLServerAltCert, ssl.SSLServerAltKey)
		if err != nil {
			return nil, fmt.Errorf("tls: load alt cert %q: %w", ssl.SSLServerAltCert, err)
		}
		certs = append(certs, alt)
	}
	minVersion, err := ParseMinTLS(ssl.SSLMinProtocol)
	if err != nil {
		return nil, fmt.Errorf("tls: %w", err)
	}
	return &tls.Config{Certificates: certs, MinVersion: minVersion}, nil
}

func expandEnv(cfg *Config) {
	cfg.General.SSL.SSLServerCert = expand(cfg.General.SSL.SSLServerCert)
	cfg.General.SSL.SSLServerKey = expand(cfg.General.SSL.SSLServerKey)
	cfg.General.SSL.SSLServerAltCert = expand(cfg.General.SSL.SSLServerAltCert)
	cfg.General.SSL.SSLServerAltKey = expand(cfg.General.SSL.SSLServerAltKey)
	cfg.InternalTLS.Cert = expand(cfg.InternalTLS.Cert)
	cfg.InternalTLS.Key = expand(cfg.InternalTLS.Key)
	cfg.InternalTLS.CA = expand(cfg.InternalTLS.CA)
	for _, e := range cfg.Services.Entries() {
		expandSvcSSL(*e.Svc)
	}
	cfg.DirectorService.API.Token = expand(cfg.DirectorService.API.Token)
	cfg.DirectorService.RingSecret = expand(cfg.DirectorService.RingSecret)
	cfg.JMAPLoginService.WebSocketTicketKey = expand(cfg.JMAPLoginService.WebSocketTicketKey)
	cfg.BackendAPI.Token = expand(cfg.BackendAPI.Token)
	cfg.Auth.Token.RedisPassword = expand(cfg.Auth.Token.RedisPassword)
	cfg.Auth.Cache.DigestKey = expand(cfg.Auth.Cache.DigestKey)
	cfg.AuthService.ResumeTicketKey = expand(cfg.AuthService.ResumeTicketKey)
	cfg.WardenService.RedisPassword = expand(cfg.WardenService.RedisPassword)
	cfg.LocksService.RedisPassword = expand(cfg.LocksService.RedisPassword)
	cfg.Auth.Token.SentinelPassword = expand(cfg.Auth.Token.SentinelPassword)
	cfg.WardenService.SentinelPassword = expand(cfg.WardenService.SentinelPassword)
	cfg.LocksService.SentinelPassword = expand(cfg.LocksService.SentinelPassword)
	cfg.Protocol.Submission.Relay.Password = expand(cfg.Protocol.Submission.Relay.Password)
	for i := range cfg.Auth.Passdb {
		cfg.Auth.Passdb[i].DSN = expand(cfg.Auth.Passdb[i].DSN)
		cfg.Auth.Passdb[i].PasswdFile = expand(cfg.Auth.Passdb[i].PasswdFile)
		cfg.Auth.Passdb[i].StaticPassword = expand(cfg.Auth.Passdb[i].StaticPassword)
	}
	for i := range cfg.Auth.MasterUsers.Masterdb {
		cfg.Auth.MasterUsers.Masterdb[i].DSN = expand(cfg.Auth.MasterUsers.Masterdb[i].DSN)
		cfg.Auth.MasterUsers.Masterdb[i].PasswdFile = expand(cfg.Auth.MasterUsers.Masterdb[i].PasswdFile)
		cfg.Auth.MasterUsers.Masterdb[i].StaticPassword = expand(cfg.Auth.MasterUsers.Masterdb[i].StaticPassword)
	}
	for i := range cfg.Auth.OAuth2 {
		cfg.Auth.OAuth2[i].ClientSecret = expand(cfg.Auth.OAuth2[i].ClientSecret)
	}
	cfg.Auth.Policy.APIHeader = expand(cfg.Auth.Policy.APIHeader)
	cfg.Auth.Policy.HashNonce = expand(cfg.Auth.Policy.HashNonce)
	// Dict connection settings (dsn, addr, password, ...) commonly come from a
	// secret via ${ENV}. Settings is a shared map, so mutating it in place is
	// visible through cfg.Dicts.
	for _, dc := range cfg.Dicts {
		for k, v := range dc.Settings {
			if s, ok := v.(string); ok {
				dc.Settings[k] = expand(s)
			}
		}
	}
}

func expandSvcSSL(svc *ServiceConfig) {
	if svc == nil || svc.SSL == nil {
		return
	}
	svc.SSL.SSLServerCert = expand(svc.SSL.SSLServerCert)
	svc.SSL.SSLServerKey = expand(svc.SSL.SSLServerKey)
	svc.SSL.SSLServerAltCert = expand(svc.SSL.SSLServerAltCert)
	svc.SSL.SSLServerAltKey = expand(svc.SSL.SSLServerAltKey)
}

func expand(s string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	return os.ExpandEnv(s)
}

// sslRequiredListeners are the STARTTLS login listeners ssl_mode required applies to.
var sslRequiredListeners = map[string]bool{"imap_login": true, "pop3_login": true, "submission_login": true, "managesieve_login": true}

// checkSSLRequired refuses ssl_mode required where it means nothing, and with
// auth_allow_cleartext true, which it contradicts.
func checkSSLRequired(cfg *Config) error {
	for _, e := range cfg.Services.Entries() {
		svc := *e.Svc
		if !svc.SSLRequired() {
			continue
		}
		if !sslRequiredListeners[e.Name] {
			return fmt.Errorf("config: services.%s.ssl_mode: required applies to the STARTTLS login listeners only "+
				"(imap_login, pop3_login, submission_login, managesieve_login)", e.Name)
		}
		if svc.CleartextAllowed() {
			return fmt.Errorf("config: services.%s sets ssl_mode: required with auth_allow_cleartext: true; "+
				"required refuses every login before TLS, so the two cannot hold together", e.Name)
		}
	}
	return nil
}

// CheckListenerTLS compares what a listener declares against the certificate
// configured for it. An implicit-TLS listener with none is an error: it would
// serve its protocol in the clear on a port that is TLS by definition. A
// STARTTLS listener only loses the advertisement, which a client can see and
// refuse, so that warns. name is the config path, used in the message.
func CheckListenerTLS(name string, svc *ServiceConfig, ssl SSLConfig) (warning string, err error) {
	if svc == nil || !svc.Active() {
		return "", nil
	}
	if svc.SSL != nil {
		ssl = *svc.SSL
	}
	if ssl.SSLServerCert != "" && ssl.SSLServerKey != "" {
		return "", nil
	}
	switch strings.ToLower(svc.SSLMode) {
	case "required":
		return "", fmt.Errorf("config: %s declares ssl_mode: required but no certificate is configured "+
			"(set general.ssl.tls_cert/tls_key, or %s.ssl); no client could ever log in", name, name)
	case "ssl":
		return "", fmt.Errorf("config: %s declares ssl_mode: ssl but no certificate is configured "+
			"(set general.ssl.tls_cert/tls_key, or %s.ssl); refusing to serve this listener in the clear", name, name)
	case "starttls":
		return fmt.Sprintf("%s declares ssl_mode: starttls but no certificate is configured; "+
			"STARTTLS will not be advertised and clients requiring it cannot connect", name), nil
	}
	return "", nil
}

// validateStorageEscapeChar refuses a value that cannot do the job, rather than
// accepting it and producing folders that never list.
//
// One byte, because the escaper reads escape[0] and a longer value would be
// silently truncated to something the operator did not choose. And punctuation,
// because a letter or digit makes every escaped name unreadable on disk and
// collides with the alphabets around it -- modified-UTF-7 output is base64, so
// an escape character drawn from that alphabet sits inside encoded text.
//
// The ordering fix (escape before encode) means such a character no longer
// corrupts the round trip, but it is still the wrong thing to hand an operator:
// the value is unreachable to reason about and the failure it used to cause was
// silent (#1078).
// validateIndexKeep refuses a kept index without bounds: 0 idle time turns
// keeping off, but a cap of 0 users or folders would keep without limit.
func validateIndexKeep(s StorageConfig) error {
	switch {
	case s.MailIndexKeepIdle < 0:
		return fmt.Errorf("storage.mail_index_keep_idle %d: seconds, 0 or more", s.MailIndexKeepIdle)
	case s.MailIndexKeepUsers < 1:
		return fmt.Errorf("storage.mail_index_keep_users %d: at least 1", s.MailIndexKeepUsers)
	case s.MailIndexKeepFolders < 1:
		return fmt.Errorf("storage.mail_index_keep_folders %d: at least 1", s.MailIndexKeepFolders)
	}
	return nil
}

func validateStorageEscapeChar(c string) error {
	if c == "" {
		return nil // escaping disabled
	}
	if len(c) != 1 {
		return fmt.Errorf("config: storage.mailbox_list_storage_escape_char must be a single byte, got %q", c)
	}
	b := c[0]
	switch {
	case b >= 'A' && b <= 'Z', b >= 'a' && b <= 'z', b >= '0' && b <= '9', b == '+', b == ',':
		return fmt.Errorf("config: storage.mailbox_list_storage_escape_char %q is in the modified-UTF-7 base64 alphabet; "+
			"pick punctuation outside it, such as \"^\"", c)
	case b == '.', b == '/':
		return fmt.Errorf("config: storage.mailbox_list_storage_escape_char %q is a hierarchy separator", c)
	case b == '&':
		return fmt.Errorf("config: storage.mailbox_list_storage_escape_char %q is the modified-UTF-7 shift character", c)
	case b < 0x21 || b > 0x7e:
		return fmt.Errorf("config: storage.mailbox_list_storage_escape_char %q must be printable ASCII", c)
	}
	return nil
}

// ValidateNamespaceTypes refuses a namespace type the server does not
// implement, rather than dropping the namespace with a log line.
//
// Skipping loses the whole namespace, and every mailbox addressed under its
// prefix silently becomes a personal folder whose name happens to start with
// the prefix. One user creates it in their own store, another looks in theirs
// and is told it does not exist, and no ACL grant can bridge them, because
// there is no shared mailbox to grant anything on.
//
// That is what "type: public" produced -- a plausible value the documentation
// never listed, since a public namespace is declared as type: shared with a
// public prefix and location (#1086).
//
// An absent type is refused with the rest, because the builder refuses it too:
// it falls into the same default branch and is dropped. Accepting it here would
// leave one value that passes startup and then vanishes -- the very failure
// this check exists to prevent, kept alive for the field that is easiest to
// forget.
// Exported so the backend package can assert that its builder accepts exactly
// this set: the two disagreed once, on the absent type, and each side's own
// tests passed.
func ValidateNamespaceTypes(namespaces []NamespaceConfig) error {
	for i, ns := range namespaces {
		// TrimSpace as well as ToLower, because the builder does: without it a
		// stray space fails startup on a type the builder would have accepted.
		// The two sets have to be the same set, in both directions.
		switch strings.ToLower(strings.TrimSpace(ns.Type)) {
		case "personal", "shared", "other", "other_users":
		default:
			return fmt.Errorf("config: namespace %d (prefix %q) has unknown type %q; "+
				"valid types are personal, shared and other -- a public namespace is "+
				"type: shared with its own prefix and location", i, ns.Prefix, ns.Type)
		}
		if _, ok := mailbox.NamespaceListMode(ns.Prefix, ns.List); !ok {
			return fmt.Errorf("config: namespace %d (prefix %q) has unknown list mode %q; "+
				"valid values are yes, children and no", i, ns.Prefix, ns.List)
		}
		if err := validateOwnerTemplatedNamespace(i, ns); err != nil {
			return err
		}
		if err := validateNamespaceMailboxes(namespaces, i); err != nil {
			return err
		}
	}
	return validateNamespaceFileSlugs(namespaces)
}

// validateSharedNamespacesNeedACL refuses a non-personal namespace with ACL off:
// every user would read, write and expunge every mailbox under it.
func validateSharedNamespacesNeedACL(namespaces []NamespaceConfig, aclEnabled bool) error {
	if aclEnabled {
		return nil
	}
	for i, ns := range namespaces {
		if t := strings.ToLower(strings.TrimSpace(ns.Type)); t != "personal" {
			return fmt.Errorf("config: namespace %d (type %s, prefix %q) opens its mailboxes to every user "+
				"while acl.enabled is false; set acl.enabled: true and grant access by ACL "+
				"(anyone lrs for a folder everyone may read)", i, t, ns.Prefix)
		}
	}
	return nil
}

// validateRedisSentinels refuses half a Sentinel configuration in any block
// that opens a Redis client, naming the key that is missing.
func validateRedisSentinels(cfg *Config) error {
	checks := []struct {
		prefix string
		s      redisopt.Sentinel
	}{
		{"locks_service.", cfg.LocksService.Sentinel()},
		{"auth.token.", cfg.Auth.Token.Sentinel()},
		{"warden_service.", cfg.WardenService.Sentinel()},
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Dicts)) {
		if dc := cfg.Dicts[name]; dc.Driver == "redis" {
			checks = append(checks, struct {
				prefix string
				s      redisopt.Sentinel
			}{"dicts." + name + ".settings.", redisopt.SentinelFromSettings(dc.Settings)})
		}
	}
	for _, c := range checks {
		if err := c.s.Check(c.prefix); err != nil {
			return fmt.Errorf("config: %w", err)
		}
	}
	return nil
}

// Sentinel is the block's sentinel_* keys.
func (c LocksServiceConfig) Sentinel() redisopt.Sentinel {
	return redisopt.Sentinel{Addrs: c.SentinelAddrs, Master: c.SentinelMaster, User: c.SentinelUser, Password: c.SentinelPassword}
}

// Sentinel is the block's sentinel_* keys.
func (c AuthTokenConfig) Sentinel() redisopt.Sentinel {
	return redisopt.Sentinel{Addrs: c.SentinelAddrs, Master: c.SentinelMaster, User: c.SentinelUser, Password: c.SentinelPassword}
}

// Sentinel is the block's sentinel_* keys.
func (c WardenServiceConfig) Sentinel() redisopt.Sentinel {
	return redisopt.Sentinel{Addrs: c.SentinelAddrs, Master: c.SentinelMaster, User: c.SentinelUser, Password: c.SentinelPassword}
}

// validateDictPrefixes refuses a %-variable in a dict prefix: a dict opens once
// per process, nothing expands it, and the key already carries priv/<user>/.
func validateDictPrefixes(dicts map[string]DictConfig) error {
	for _, name := range slices.Sorted(maps.Keys(dicts)) {
		dc := dicts[name]
		if prefix, _ := dc.Settings["prefix"].(string); dc.Driver != "file" && strings.Contains(prefix, "%") {
			return fmt.Errorf("config: dict %q prefix %q holds a %%-variable, which is never expanded: "+
				"the dict opens once per process and every user would share the literal; "+
				"drop it, the key already carries priv/<user>/", name, prefix)
		}
	}
	return nil
}

// validateNamespaceMailboxes refuses an unknown auto mode or attribute, auto in
// a namespace with no store of its own, and special_use outside the personal one.
func validateNamespaceMailboxes(namespaces []NamespaceConfig, i int) error {
	ns := namespaces[i]
	if len(ns.Mailboxes) == 0 {
		return nil
	}
	shapes := NamespaceShapes(namespaces)
	primary := i == mailbox.PrimaryPersonalIndex(shapes)
	for _, name := range sortedMailboxNames(ns.Mailboxes) {
		mb := ns.Mailboxes[name]
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("config: namespace %d (prefix %q) has a mailboxes entry with no name", i, ns.Prefix)
		}
		mode, ok := mailbox.NormalizeAuto(mb.Auto)
		if !ok {
			return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q has unknown auto %q; "+
				"valid values are no, create and subscribe", i, ns.Prefix, name, mb.Auto)
		}
		if mode != mailbox.AutoNo && strings.HasPrefix(strings.ToLower(strings.TrimSpace(ns.Location)), "virtual:") {
			return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q has auto %s, but a virtual "+
				"mailbox is made by its configuration file", i, ns.Prefix, name, mode)
		}
		if mode != mailbox.AutoNo && !primary && !namespaceHoldsItsOwnStore(shapes, i, ns) {
			return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q has auto %s, but the namespace "+
				"has no store of its own to create it in", i, ns.Prefix, name, mode)
		}
		if err := validateAutoexpunge(shapes, i, ns, name, mb, mode, primary); err != nil {
			return err
		}
		attr := strings.TrimSpace(mb.SpecialUse)
		if attr == "" {
			continue
		}
		if !mailbox.IsSpecialUseAttr(attr) {
			return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q has special_use %q, which is not "+
				"a special-use attribute", i, ns.Prefix, name, attr)
		}
		if !primary {
			return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q has special_use %s; special_use "+
				"is kept for the personal namespace only", i, ns.Prefix, name, attr)
		}
	}
	return nil
}

// validateAutoexpunge refuses an expunge rule that does not parse, one in a
// namespace with no store of its own, and a mask that would also be made.
func validateAutoexpunge(shapes []mailbox.NamespaceShape, i int, ns NamespaceConfig, name string,
	mb NamespaceMailboxConfig, mode string, primary bool) error {
	age, err := ParseInterval(mb.Autoexpunge)
	if err != nil {
		return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q autoexpunge: %w", i, ns.Prefix, name, err)
	}
	if mb.AutoexpungeMaxMails < 0 {
		return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q has autoexpunge_max_mails %d; "+
			"0 is off, above 0 the most messages the folder keeps", i, ns.Prefix, name, mb.AutoexpungeMaxMails)
	}
	if age == 0 && mb.AutoexpungeMaxMails == 0 {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(ns.Location)), "virtual:") {
		return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q has an autoexpunge rule, but a "+
			"virtual mailbox holds no messages of its own to expunge", i, ns.Prefix, name)
	}
	if !primary && !namespaceHoldsItsOwnStore(shapes, i, ns) {
		return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q has an autoexpunge rule, but the "+
			"namespace has no store of its own", i, ns.Prefix, name)
	}
	if mailbox.IsAutoexpungeMask(name) && mode != mailbox.AutoNo {
		return fmt.Errorf("config: namespace %d (prefix %q) mailbox %q is a mask for its autoexpunge rule "+
			"and has auto %s; a mask names no one folder to make, so set auto: no", i, ns.Prefix, name, mode)
	}
	return nil
}

// namespaceHoldsItsOwnStore is a personal namespace with its own store, or a
// shared one at a fixed location: somewhere a mailbox can be made for the user.
func namespaceHoldsItsOwnStore(shapes []mailbox.NamespaceShape, i int, ns NamespaceConfig) bool {
	if mailbox.OwnsStore(shapes, i) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(ns.Type), "shared") &&
		strings.TrimSpace(ns.Location) != "" && !mailbox.PrefixIsOwnerTemplated(ns.Prefix)
}

func sortedMailboxNames(m map[string]NamespaceMailboxConfig) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// PersonalAutoMailboxes is the primary personal namespace's mailboxes block,
// for a server that sees that namespace only; with no namespaces configured,
// the default set.
func (cfg *Config) PersonalAutoMailboxes() map[string]mailbox.AutoMailbox {
	if i := mailbox.PrimaryPersonalIndex(NamespaceShapes(cfg.Namespaces)); i >= 0 {
		return cfg.Namespaces[i].AutoMailboxes()
	}
	if len(cfg.Namespaces) == 0 {
		return mailbox.DefaultMailboxes()
	}
	return nil
}

// foldSpecialUse makes imap_special_use_defaults and the personal namespace's
// special_use one map; one name with two different attributes refuses startup.
func (cfg *Config) foldSpecialUse() error {
	i := mailbox.PrimaryPersonalIndex(NamespaceShapes(cfg.Namespaces))
	if i < 0 || len(cfg.Namespaces[i].Mailboxes) == 0 {
		return nil
	}
	ns := cfg.Namespaces[i]
	for _, name := range sortedMailboxNames(ns.Mailboxes) {
		attr := strings.TrimSpace(ns.Mailboxes[name].SpecialUse)
		if attr == "" {
			continue
		}
		if prev, ok := cfg.Protocol.IMAP.SpecialUseDefaults[name]; ok && prev != attr {
			return fmt.Errorf("config: mailbox %q has special_use %s in namespaces.mailboxes and %s in "+
				"imap_special_use_defaults; give it one", name, attr, prev)
		}
		if cfg.Protocol.IMAP.SpecialUseDefaults == nil {
			cfg.Protocol.IMAP.SpecialUseDefaults = map[string]string{}
		}
		cfg.Protocol.IMAP.SpecialUseDefaults[name] = attr
	}
	return nil
}

// NamespaceShapes is the set as pkg/mailbox reads it, so the loader and a
// session decide which namespace owns INBOX by one rule (#2038).
func NamespaceShapes(namespaces []NamespaceConfig) []mailbox.NamespaceShape {
	out := make([]mailbox.NamespaceShape, len(namespaces))
	for i, ns := range namespaces {
		out[i] = mailbox.NamespaceShape{Type: ns.Type, Location: ns.Location, Inbox: ns.Inbox}
	}
	return out
}

// validateNamespaceFileSlugs fails startup when two namespaces would write their
// per-namespace state to the same filename. The slug is one path segment, so a
// separator inside a prefix becomes '-' (#1159) -- which means "Public/Team/"
// and "Public-Team/" reduce alike. Silently sharing one subscriptions file would
// make each namespace show the other's subscriptions; naming the pair at startup
// costs nothing and cannot be mistaken for a storage bug later.
func validateNamespaceFileSlugs(namespaces []NamespaceConfig) error {
	seen := make(map[string]int, len(namespaces))
	shapes := NamespaceShapes(namespaces)
	for i, ns := range namespaces {
		slug := mailbox.SubsFileFor(shapes, i, ns.Prefix, ns.Separator)
		if j, dup := seen[slug]; dup {
			return fmt.Errorf("config: namespaces %d (prefix %q) and %d (prefix %q) both use the on-disk name %q "+
				"for their per-namespace state; give one a distinct prefix", j, namespaces[j].Prefix, i, ns.Prefix, slug)
		}
		seen[slug] = i
	}
	return nil
}

// KeepsSubscriptions reports whether this namespace stores subscriptions for the
// mailboxes under it, or delegates them to the namespace that does (the
// subscriber's own, normally the personal one).
//
//   - personal: always keeps them. It is the store of last resort, so a
//     deployment always has at least one namespace that can hold a subscription.
//   - owner-templated: never keeps them. Its storage is resolved per owner at
//     runtime, so "the namespace's own subscription file" names no owner at all
//     -- a configuration without a meaning rather than a dangerous one. Asking
//     for one fails at startup rather than picking an owner silently.
//   - fixed shared/public: keeps them unless told otherwise. That is both the
//     current behaviour and the reference default, and a shared subscription
//     file is a real feature there (a site-wide list). An operator can delegate
//     them deliberately with subscriptions: false.
func (ns NamespaceConfig) KeepsSubscriptions() bool {
	return mailbox.NamespaceKeepsSubscriptions(ns.Type, ns.Prefix, ns.Subscriptions)
}

// validateOwnerTemplatedNamespace fails startup, loudly, on a misconfigured
// owner-templated namespace -- a prefix carrying the owner variable (%u).
//
// A new kind of namespace that is silently skipped is the #1087 failure from
// the other side: type: public was dropped without a word and cost a day. A
// templated namespace whose location does not resolve per owner is the same
// trap wearing config -- it would open every owner's space at one shared path,
// the parallel-tree shape this project keeps closing. So it is refused at
// startup rather than accepted and left to misbehave.
//
// Checked: the location is set and is itself templated (carries a per-owner
// variable), and the prefix is <literal>%u followed by the separator or nothing
// -- the shape the resolver (extractOwner) parses. A richer post-variable
// literal is not yet supported, so it fails here rather than resolves wrongly.
func validateOwnerTemplatedNamespace(i int, ns NamespaceConfig) error {
	if !mailbox.PrefixIsOwnerTemplated(ns.Prefix) {
		return nil
	}
	loc := strings.TrimSpace(ns.Location)
	if loc == "" {
		return fmt.Errorf("config: namespace %d (prefix %q) is owner-templated (%s in the prefix) "+
			"but has no location; it cannot resolve to per-owner storage", i, ns.Prefix, mailbox.OwnerVar)
	}
	if !containsOwnerLocationVar(loc) {
		return fmt.Errorf("config: namespace %d (prefix %q) is owner-templated but its location %q carries no "+
			"per-owner variable (%%h/%%u/%%n/%%d); it would open every owner's space at one shared path", i, ns.Prefix, ns.Location)
	}
	sep := strings.TrimSpace(ns.Separator)
	if sep == "" {
		sep = "/"
	}
	if ns.Subscriptions != nil && *ns.Subscriptions {
		return fmt.Errorf("config: namespace %d (prefix %q) is owner-templated and cannot keep its own "+
			"subscription file: its storage is resolved per owner at runtime, so the file would name no "+
			"owner; remove subscriptions: true and they follow the subscriber", i, ns.Prefix)
	}
	if mode, ok := mailbox.NamespaceListMode(ns.Prefix, ns.List); ok && mode == "yes" && strings.TrimSpace(ns.List) != "" {
		return fmt.Errorf("config: namespace %d (prefix %q) is owner-templated and cannot list its own "+
			"node: the unexpanded template is not a mailbox and cannot become one; remove list: yes and "+
			"the children list themselves (list: children)", i, ns.Prefix)
	}
	_, after, _ := strings.Cut(ns.Prefix, mailbox.OwnerVar)
	if after != "" && after != sep {
		return fmt.Errorf("config: namespace %d (prefix %q) puts %q after the owner variable; v1 supports "+
			"only <literal>%s followed by the separator %q or nothing", i, ns.Prefix, after, mailbox.OwnerVar, sep)
	}
	return nil
}

// containsOwnerLocationVar reports whether a location template carries a
// variable that varies per owner.
func containsOwnerLocationVar(loc string) bool {
	for _, v := range []string{"%h", "%u", "%n", "%d"} {
		if strings.Contains(loc, v) {
			return true
		}
	}
	return false
}

// FTS storage types. The vocabulary is closed: an unknown value fails
// startup rather than falling back, so a typo cannot silently pick a
// durability policy (the list-mode precedent).
const (
	FTSStorageLocal = "local"
	FTSStorageNFS   = "nfs"
)

// NormalizeFTSStorageType resolves the operator's fts_storage_type. Unset
// means local: of the two, it is the one that performs the extra durability
// work, so an unconfigured deployment is the safe one.
func NormalizeFTSStorageType(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return FTSStorageLocal, true
	case FTSStorageLocal:
		return FTSStorageLocal, true
	case FTSStorageNFS:
		return FTSStorageNFS, true
	}
	return "", false
}

// ValidatePathTemplates refuses a path template nothing can expand.
//
// The alternative is what we had: an unknown sequence passed through verbatim,
// so a template copied from a newer reference config produced a directory
// literally named "%{user | sha1 % 256 | hex(2)}" -- created, written to, and
// never mentioned. A path we cannot expand is a misconfiguration, and the place
// to say so is startup, not the first delivery.
func ValidatePathTemplates(sc *StorageConfig) error {
	for _, t := range []struct {
		key   string
		value string
	}{
		// The canonical spellings: an operator who wrote mail_index_path and
		// got a refusal naming index_dir would go looking for a key that is
		// not in their file. The alt path is one entry now, because it is one
		// key.
		{"mail_home", sc.MailHome},
		{"mail_path", sc.MailPath},
		{"mail_inbox_path", sc.MailInboxPath},
		{"mail_index_path", sc.MailIndexPath},
		{"mail_control_path", sc.MailControlPath},
		{"mail_volatile_path", sc.MailVolatilePath},
		{"mail_alt_path", sc.MailAltPath},
	} {
		if t.value == "" {
			continue
		}
		if err := mailbox.ValidateTemplate(t.value); err != nil {
			return fmt.Errorf("config: storage.%s: %w", t.key, err)
		}
	}
	return nil
}

// ValidateFTSIndexRoot refuses a storage driver the FTS engine cannot use.
//
// Only posix exists. An unimplemented driver -- "s3:", "obox:" -- would
// otherwise be taken for part of a path and the index would land in a
// directory named after it, which is the shape of failure that cost a day in
// #1086: a plausible value, accepted, doing something other than what it says.
//
// A bare path is accepted and means posix, because the key shipped without a
// prefix and existing values are written that way.
func ValidateFTSIndexRoot(root string) error {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil // keep the index inside the mail tree
	}
	driver, rest, ok := strings.Cut(root, ":")
	if !ok {
		return nil // bare path
	}
	if strings.ToLower(driver) != "posix" {
		return fmt.Errorf("config: fts_index_root %q names storage driver %q; only posix is implemented "+
			"(write posix:prefix=%s, or a bare path)", root, driver, rest)
	}
	// Either the reference's fs-api argument or a bare path. An argument that
	// is not "prefix" is refused rather than read as a path: fts_index_root
	// "posix:size=10" would otherwise put the index in a directory called
	// "size=10".
	if arg, val, isArg := strings.Cut(rest, "="); isArg {
		if strings.ToLower(strings.TrimSpace(arg)) != "prefix" {
			return fmt.Errorf("config: fts_index_root %q sets %q; the posix driver takes prefix=<path>", root, arg)
		}
		rest = val
	}
	if strings.TrimSpace(rest) == "" {
		return fmt.Errorf("config: fts_index_root %q has no path after the driver", root)
	}
	return nil
}

// defaultHostname is what this host calls itself when nothing says otherwise.
//
// os.Hostname rather than a literal: a literal is wrong on every deployment
// equally, which is how "yarilo" ended up in the domain part of message
// identifiers that outlive the deployment (#1506). An empty result is left
// empty for validate to refuse, rather than papered over here.
func defaultHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

// SubmissionHostname is the name submission announces: its own key when set,
// otherwise the installation's.
//
// Resolved here rather than at each call site, because "when set" cannot be
// read off the struct: a submission hostname of "" is indistinguishable from
// an absent one once unmarshalled, and four call sites deciding that
// separately is four chances to decide it differently.
func (cfg *Config) SubmissionHostname() string {
	if cfg.Protocol.Submission.Hostname != "" {
		return cfg.Protocol.Submission.Hostname
	}
	return cfg.Hostname
}

// warnChartSkew says so when the ConfigMap was rendered by a different chart
// version than the binary was built beside.
//
// Versions, not commits: dozens of commits share one chart version on develop,
// so dev.5 and dev.10 are both silent against the same chart. What this catches
// is a chart from another RELEASE -- most usefully an older one, whose
// templates do not render keys this binary reads.
//
// `helm upgrade --set image.tag=X` deploys a new image with whatever chart the
// working copy holds, and nothing reports the pairing. A gate run got a binary
// that reads a config key the chart in the checkout did not render: the key was
// simply absent, the binary used its default, and the symptom -- three pod
// names where one configured hostname was expected -- read as the code taking
// the wrong knob (#1509).
//
// Both values are the CHART's version, not the image tag, so they are equal on
// develop, where the chart stands still while dev images are numbered, and on
// master, where the two rise together.
//
// A warning rather than a refusal: an operator may have a reason, and a mail
// server that will not start because two strings differ is a worse failure than
// the one being guarded.
// minConfigSchema is the schema this binary needs the ConfigMap to have been
// rendered at. Raised in the same commit that starts reading a key the chart
// did not render before, together with the entry in schemaAdditions below and
// the bump in values.yaml.
const minConfigSchema = 58

// schemaAdditions names what each schema version started rendering, so a
// warning can say which settings are being defaulted rather than only that a
// number is behind. Keyed by the version that introduced them.
//
// Version 1 is what a chart that never heard of the schema does not render.
// Not empty: a ConfigMap from such a chart reports 0, and a warning that named
// nobody would be the "N is lower than M" the version number alone already
// gives.
var schemaAdditions = map[int][]string{
	1:  {"chart_version", "config_schema_version", "hostname", "lmtp_add_message_id"},
	47: {"protocol.managesieve.session_survival.enabled"},
	48: {"protocol.pop3.session_survival.enabled", "protocol.pop3.pop3_resume_state_max_size"},
	49: {"sieve.sieve_scripts_lock_wait"},
	50: {"protocol.pop3.pop3_idle_timeout", "protocol.pop3.pop3_max_bad_commands"},
	51: {"fts.fts_search_poll_interval_ms", "fts.fts_search_stall_timeout_ms", "fts.fts_index_busy_retries",
		"fts.fts_index_busy_retry_delay_ms", "fts.fts_index_busy_retry_max_delay"},
	52: {"fts.fts_index_db_lock_attempts", "fts.fts_index_db_lock_retry_delay_ms",
		"locks_client.locks_client_default_wait", "locks_client.locks_client_busy_backoff_max_ms"},
	53: {"locks_client.locks_client_busy_backoff_min_ms"},
	54: {"locks_service.locks_service_wait_backstop_ms", "locks_service.locks_service_wake_ping_ms",
		"locks_service.locks_service_wake_retry_ms"},
	55: {"fts.fts_index_reconcile_after_ms"},
	56: {"backend_register.reconnect_backoff_min_ms", "backend_register.reconnect_backoff_max_ms",
		"backend_register.dial_timeout_ms", "backend_register.backoff_reset_intervals", "backend_register.leave_flush_ms"},
	57: {"fts.fts_index_write_idle_ms"},
	58: {"director_service.join_ready_wait"},
	2:  {"mailboxes", "lda_mailbox_autocreate", "lda_mailbox_autosubscribe"},
	3:  {"quota_full_tempfail"},
	4:  {"quota_status_success", "quota_status_toolarge", "quota_status_overquota"},
	5:  {"lmtp_proxy_timeout"},
	6:  {"login_proxy_timeout"},
	7:  {"managesieve_max_line_length"},
	8:  {"lmtp_max_recipients"},
	9:  {"oauth2_grant_url", "oauth2_local_keys", "oauth2_force_introspection", "oauth2_tls_ca"},
	10: {"oauth2_jwks_unknown_kid_interval_seconds"},
	11: {"sieve_max_num_scripts"},
	12: {"sieve_max_storage"},
	13: {"submission_relay_master_user", "submission_relay_ssl_ca"},
	14: {"jmap_submission_ttl_seconds"},
	15: {"sieve_vacation_min_period", "sieve_vacation_max_period", "sieve_vacation_default_period",
		"sieve_vacation_default_subject", "sieve_vacation_default_subject_template", "sieve_vacation_use_original_recipient",
		"sieve_vacation_check_recipient", "sieve_vacation_send_from_recipient", "sieve_vacation_to_header_ignore_envelope"},
	16: {"sieve_global"},
	17: {"sieve_global_extensions"},
	18: {"submission_client_workarounds"},
	19: {"address", "socket_mode", "socket_group", "master_socket_mode", "master_socket_group"},
	20: {"imap_login", "imaps_login", "pop3_login", "pop3s_login", "submission_login", "submissions_login",
		"lmtp_login", "managesieve_login", "jmap_login"},
	21: {"master_session_users"},
	22: {"dict_service.socket_mode", "dict_service.socket_group"},
	23: {"protocol.imap.mail_max_userip_connections", "protocol.pop3.mail_max_userip_connections",
		"protocol.submission.mail_max_userip_connections", "protocol.lmtp.mail_max_userip_connections",
		"protocol.managesieve.mail_max_userip_connections", "protocol.jmap.mail_max_userip_connections"},
	24: {"protocol.jmap.jmap_limit_retry_after"},
	25: {"warden_service.fail_open"},
	26: {"director_service.director_domain_rebalance_min_sessions"},
	27: {"locks_service.sentinel_addrs", "locks_service.sentinel_master", "locks_service.sentinel_user", "locks_service.sentinel_password",
		"auth.token.sentinel_addrs", "auth.token.sentinel_master", "auth.token.sentinel_user", "auth.token.sentinel_password",
		"warden_service.sentinel_addrs", "warden_service.sentinel_master", "warden_service.sentinel_user", "warden_service.sentinel_password"},
	28: {"auth.auth_username_format"},
	29: {"jmap_login_service.client_ip_header"},
	30: {"services.imap_login.auth_allow_cleartext", "services.pop3_login.auth_allow_cleartext",
		"services.managesieve_login.auth_allow_cleartext", "services.jmap_login.auth_allow_cleartext"},
	31: {"sieve.sieve_submission_ssl_verify", "sieve.sieve_submission_ssl_ca"},
	32: {"storage.mail_crypt", "storage.mail_temp_dir"},
	33: {"sieve.sieve_send_rate_limit"},
	34: {"sieve.sieve_redirect_duplicate_period"},
	35: {"sieve.sieve_from_envelope_recipient"},
	36: {"storage.mail_index_keep_idle", "storage.mail_index_keep_users", "storage.mail_index_keep_folders"},
	37: {"auth.cache.driver", "auth.cache.key_prefix", "auth.cache.digest_key"},
	40: {"auth.mechanisms", "login.login_greeting_timeout"},
	41: {"protocol.imap.compress_deflate", "protocol.imap.compress_memory_guard"},
	42: {"storage.autoexpunge_batch", "storage.autoexpunge_rename_stamp_skew"},
	46: {"login.backend_leave_wait"},
	45: {"protocol.imap.session_survival.enabled", "protocol.jmap.session_survival.enabled"},
	44: {"login.backend_resume_window", "login.backend_user_timeout", "login.resume_held_commands",
		"protocol.imap.imap_resume_state_max_size", "auth_service.resume_ticket_key",
		"login.pre_auth_timeout", "login.auth_handshake_poll_ms", "login.client_gone_grace",
		"login.director_lookup_timeout", "login.director_reconnect_backoff_min", "login.director_reconnect_backoff_max",
		"login.kick_reconnect_delay_ms", "login.preamble_read_timeout", "login.backend_reroutes",
		"login.compress_guard_refresh_ms", "login.compress_quiet_ms", "login.compress_memory_share",
		"auth_client.auth_client_master_lookup_timeout",
		"auth_service.sasl_exchange_ttl", "auth_service.startup_retry_delay_ms", "auth_service.dial_check_timeout",
		"auth_service.max_concurrent_requests", "protocol.imap.shared_acl_lookup_timeout",
		"protocol.submission.client_idle_timeout", "protocol.submission.write_timeout",
		"protocol.lmtp.userdb_lookup_timeout", "protocol.lmtp.rate_counter_timeout"},
	43: {"protocol.imap.imap_metadata", "protocol.imap.imap_metadata_networks"},
	39: {"storage.mail_crypt.password_derivations"},
	38: {"storage.mail_crypt.keys", "storage.mail_crypt.key_type", "storage.mail_crypt.user_key",
		"storage.mail_crypt.server_public_key", "storage.mail_crypt.server_private_keys"},
}

// warnConfigSchemaSkew says which settings this binary reads that the chart
// that rendered the ConfigMap does not write.
//
// warnChartSkew cannot answer this. It compares chart versions, and the chart
// version does not move on develop -- dozens of template changes share one
// number, so a ConfigMap rendered from a stale checkout of that same number is
// silent. That is not a corner case: it is every change between two releases,
// and it once cost a day, with three pod names where one configured hostname
// was expected reading as a code defect (#1528).
// warnXClientUntrusted says when a listener takes forwarded client addresses
// while general.xclient.trusted_nets names no peer that may send them.
func warnXClientUntrusted(cfg *Config) {
	if len(cfg.General.XClient.TrustedNets) > 0 {
		return
	}
	for _, e := range cfg.Services.Entries() {
		if svc := *e.Svc; svc != nil && svc.XClient {
			slog.Warn("config: xclient_protocol is on but general.xclient.trusted_nets is empty: no forwarded client address is trusted",
				"listener", e.Name)
		}
	}
}

func warnConfigSchemaSkew(k *koanf.Koanf, fromConfig int, fromChart string) {
	if build.ChartVersion == "dev" {
		// A local build is not deployed from a chart.
		return
	}
	// No chart_version: no chart wrote the file, and what it leaves out takes
	// the defaults by design (#2453).
	if fromChart == "" || fromConfig >= minConfigSchema {
		return
	}
	missing := notSetIn(k, defaultedByOlderSchema(fromConfig, minConfigSchema, schemaAdditions))
	if len(missing) == 0 {
		return
	}
	slog.Warn("config: the ConfigMap was rendered by a chart older than this binary needs; the settings named below are absent and silently defaulted",
		"configmap_schema", fromConfig, "binary_needs", minConfigSchema, "defaulted", strings.Join(missing, ","))
}

// notSetIn keeps the keys the loaded file does not set: absent, never equal to
// the default. A dotted key is a path; a bare one is a name under any section.
func notSetIn(k *koanf.Koanf, keys []string) []string {
	segments := map[string]bool{}
	paths := k.Keys()
	for _, p := range paths {
		for _, seg := range strings.Split(p, ".") {
			segments[seg] = true
		}
	}
	var out []string
	for _, key := range keys {
		set := segments[key]
		if strings.Contains(key, ".") {
			set = k.Exists(key)
			for _, p := range paths {
				set = set || strings.HasPrefix(p, key+".")
			}
		}
		if !set {
			out = append(out, key)
		}
	}
	return out
}

// defaultedByOlderSchema names the settings a chart at have does not render
// that a binary needing want reads. Separate from the warning so the part with
// the arithmetic in it can be tested at versions this build does not have.
func defaultedByOlderSchema(have, want int, additions map[int][]string) []string {
	var missing []string
	for v := have + 1; v <= want; v++ {
		missing = append(missing, additions[v]...)
	}
	slices.Sort(missing)
	return missing
}

func warnChartSkew(fromConfig string) {
	switch {
	case build.ChartVersion == "dev":
		// A local build, which is not deployed from a chart.
	case fromConfig == "":
		// No chart wrote the file; the schema check names what it lacks (#2453).
	case fromConfig != build.ChartVersion:
		slog.Warn("config: the ConfigMap was rendered by one chart version and this binary was built beside another",
			"configmap_chart", fromConfig, "binary_built_from_chart", build.ChartVersion)
	}
}

// Gate returns the token and networks backend-api checks, or why it must not
// start.
func (c BackendAPIConfig) Gate() (string, []*net.IPNet, error) {
	return apiGate("backend_api", c.Token, c.AuthDisabled, c.AllowedNets)
}

// apiGate refuses an admin API that would answer anyone: no token without an
// explicit auth_disabled, and no allow-list entry that is not a network.
func apiGate(section, token string, disabled bool, cidrs []string) (string, []*net.IPNet, error) {
	switch {
	case token == "" && !disabled:
		return "", nil, fmt.Errorf("config: %s.token is empty; set it, or auth_disabled: true to run the API without one", section)
	case token != "" && disabled:
		return "", nil, fmt.Errorf("config: %s sets both a token and auth_disabled", section)
	}
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return "", nil, fmt.Errorf("config: %s.allowed_nets: %w", section, err)
		}
		nets = append(nets, n)
	}
	return token, nets, nil
}
