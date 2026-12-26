package mailbox

import (
	"strings"
	"time"
)

// Auto modes a configured mailbox can take: nothing, created, or created and
// subscribed in the same step.
const (
	AutoNo        = "no"
	AutoCreate    = "create"
	AutoSubscribe = "subscribe"
)

// AutoMailbox is one entry of a namespace's mailboxes block.
type AutoMailbox struct {
	Auto       string
	SpecialUse string
	// Autoexpunge is how long a message stays after it was saved, or after the
	// folder's last rename if that is later; 0 is off.
	Autoexpunge time.Duration
	// AutoexpungeMaxMails is the most messages the folder keeps; 0 is off.
	AutoexpungeMaxMails uint32
}

// HasAutoexpunge says the entry carries an expunge rule.
func (a AutoMailbox) HasAutoexpunge() bool { return a.Autoexpunge > 0 || a.AutoexpungeMaxMails > 0 }

// IsAutoexpungeMask is a configured name that stands for every folder it
// matches, as the reference reads one with * or ?.
func IsAutoexpungeMask(name string) bool { return strings.ContainsAny(name, "*?") }

// DefaultMailboxes are a personal namespace's mailboxes when the configuration
// names none: the four special-use folders, made and subscribed.
func DefaultMailboxes() map[string]AutoMailbox {
	return map[string]AutoMailbox{
		"Drafts": {Auto: AutoSubscribe, SpecialUse: `\Drafts`},
		"Junk":   {Auto: AutoSubscribe, SpecialUse: `\Junk`},
		"Sent":   {Auto: AutoSubscribe, SpecialUse: `\Sent`},
		"Trash":  {Auto: AutoSubscribe, SpecialUse: `\Trash`},
	}
}

// NormalizeAuto folds a configured auto mode; ok is false for an unknown one.
// Empty is no.
func NormalizeAuto(mode string) (string, bool) {
	switch m := strings.ToLower(strings.TrimSpace(mode)); m {
	case "", AutoNo:
		return AutoNo, true
	case AutoCreate, AutoSubscribe:
		return m, true
	default:
		return "", false
	}
}

// specialUseAttrs are the RFC 6154 attributes and RFC 8457's \Important.
var specialUseAttrs = map[string]bool{
	`\All`: true, `\Archive`: true, `\Drafts`: true, `\Flagged`: true,
	`\Junk`: true, `\Sent`: true, `\Trash`: true, `\Important`: true,
}

// IsSpecialUseAttr reports a special-use attribute a client knows.
func IsSpecialUseAttr(attr string) bool { return specialUseAttrs[attr] }
