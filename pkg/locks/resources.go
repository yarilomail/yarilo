package locks

import "strings"

// Resource-key constructors. Storage code MUST use these instead of building
// strings inline, so a future prefix change can be tracked through the
// compiler instead of grep. Naming follows the convention in
// https://doc.yarilomail.org/latest/installation/deployment.html §Deadlock prevention:
//
//	idx:<user>                  - per-user index lock (taken first)
//	mbox:<user>:<folder>        - per-mailbox lock (taken second)
//	deliver:<user>:<folder>     - per-mailbox delivery serialisation (last)
//
// Callers must always acquire in this order to avoid deadlocks.

// IndexKey returns the lock key for the per-user index.
// Acquire first in any multi-resource sequence.
func IndexKey(user string) string { return "idx:" + user }

// MdboxMapKey returns the lock key for the user-wide mdbox map
// (yarilo.map.index). The mdbox driver acquires this BEFORE any
// MailboxKey when allocating map_uids / file_ids; this is the
// strict map-then-folder order documented in the internal docs.
func MdboxMapKey(user string) string { return "mdboxmap:" + user }

// MailboxKey returns the lock key for a specific mailbox folder.
// Acquire after IndexKey, before DeliverKey.
func MailboxKey(user, folder string) string { return "mbox:" + user + ":" + folder }

// CryptJobKey is held for the length of one user's crypt status or
// re-encryption job, so two cannot run for the same user.
func CryptJobKey(user string) string { return "crypt:" + user }

// FTSKey returns the lock key serialising full-text index writes for one
// mailbox. It is deliberately NOT MailboxKey: the mail index and the full-text
// index are different resources with different writers. The FTS index has a
// single writer - yarilo-fts - and this key exists only so two of its own
// passes (after a ring move, say) cannot race the checkpoint's
// read-modify-write. Sharing MailboxKey would make every full-text pass
// contend with every session's mail-index write for a guarantee that concerns
// neither of them.
//
// folder empty is the per-user scope, used by index optimisation.
func FTSKey(user, folder string) string { return "fts:" + user + ":" + folder }

// MailboxListKey returns the event-bus resource for a user's mailbox-list
// changes (create / delete / rename / subscribe). NOTIFY watchers subscribe to
// it to learn about mailboxes appearing or disappearing after NOTIFY SET. It is
// an event channel only, never taken as a lock.
func MailboxListKey(user string) string { return "mlist:" + user }

// DeliverKey returns the lock key for serialising delivery into a mailbox.
// Acquire last. LMTP delivery uses this in addition to MailboxKey when the
// fan-out path needs to serialise per-recipient writes against IMAP STORE.
func DeliverKey(user, folder string) string { return "deliver:" + user + ":" + folder }

// SieveScriptsKey returns the lock key for a user's Sieve script directory.
// Independent of mailbox keys - Sieve updates do not interleave with mail
// writes.
func SieveScriptsKey(user string) string { return "sieve:" + user }

// ThreadsKey returns the lock key for a user's threading sidecar (GUID →
// thread, and the joins that produce it).
//
// Per user rather than per folder: a conversation spans folders, and a message
// moved from INBOX to Archive stays in the thread it was in. A per-folder key
// would let two deliveries into different folders assign two thread ids to one
// conversation.
func ThreadsKey(user string) string { return "threads:" + user }

// ThreadsMergeKey returns the lock key for merging a user's thread log into
// its base: one merge at a time, without the ThreadsKey a delivery waits on.
func ThreadsMergeKey(user string) string { return "threads-merge:" + user }

// SubscriptionsKey returns the lock key for a user's mailbox-subscription
// file (LIST-EXTENDED §SELECT SUBSCRIBED / RETURN SUBSCRIBED). Independent
// of mailbox keys - subscribe is metadata, never racing with mail writes.
func SubscriptionsKey(user string) string { return "subs:" + user }

// SubmissionsKey guards one user's EmailSubmission records.
func SubmissionsKey(user string) string { return "jmapsubmissions:" + user }

// UserCreateKey guards the creation of one user's mailbox structure. It is its
// own key: the creation takes folder locks of its own under it.
func UserCreateKey(user string) string { return "ucreate:" + user }

// WelcomeKey guards one user's welcome: its entry and the message it adds.
func WelcomeKey(user string) string { return "welcome:" + user }

// AutoexpungeKey is held while one user's expunge rules run: another process
// finding it held leaves the work to it, as the reference's lock file does.
func AutoexpungeKey(user string) string { return "autoexpunge:" + user }

// IdentitiesKey guards one user's stored JMAP identities.
func IdentitiesKey(user string) string { return "jmapidentities:" + user }

// AccountKey is the event channel of one account: every event emitted on one of
// the user's keys is delivered there too, carrying the key it was emitted on.
func AccountKey(user string) string { return accountPrefix + user }

const accountPrefix = "acct:"

// accountScoped names the keys whose events an account subscriber receives;
// the user is the key's second field.
var accountScoped = map[string]bool{
	"mbox": true, "mlist": true, "sieve": true, "subs": true, "threads": true, "jmapsubmissions": true,
	"jmapidentities": true,
}

// accountOf returns the user a key belongs to, or "" for a key no account
// subscriber hears.
func accountOf(resource string) string {
	prefix, rest, ok := strings.Cut(resource, ":")
	if !ok || !accountScoped[prefix] {
		return ""
	}
	user, _, _ := strings.Cut(rest, ":")
	return user
}

// ACLListKey returns the lock key for the per-namespace yarilo-acl-list
// global index - one file per namespace-root that mirrors which
// mailboxes have explicit ACLs. Scoped by home directory rather than
// username so two users accessing the same shared-namespace root
// serialise their index updates against each other. Independent of
// MailboxKey: per-mailbox ACL writes take MailboxKey, then briefly
// take ACLListKey to splice their change into the index.
func ACLListKey(home string) string { return "acllist:" + home }

// VirtualSyncKey holds one virtual mailbox's sync: the pass reads the records,
// decides, and rewrites them, and two passes interleaved would split a copy.
func VirtualSyncKey(user, folder string) string { return "vsync:" + user + ":" + folder }
