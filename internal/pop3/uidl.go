package pop3

import (
	"bufio"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// UIDLSettings are the settings a UIDL is made with: pop3_uidl_format,
// pop3_reuse_xuidl, pop3_uidl_duplicates and pop3_save_uidl.
type UIDLSettings struct {
	Format     string
	ReuseXUIDL bool
	Duplicates string
	Save       bool
}

// uidlSettings are the session's own.
func (o Options) uidlSettings() UIDLSettings {
	return UIDLSettings{Format: o.UIDLFormat, ReuseXUIDL: o.ReuseXUIDL, Duplicates: o.UIDLDuplicates, Save: o.SaveUIDL}
}

// uidlReader reads what a UIDL is made of besides the record: the message for
// its X-UIDL header, and its name on disk for %f and %m.
type uidlReader struct {
	open func(m *mailbox.MessageMeta) (io.ReadCloser, error)
	name func(m *mailbox.MessageMeta) string
}

// makeUIDLs is the UIDL of each of msgs, in order, as UIDL answers them.
// Priority: the X-UIDL header when reused, else the saved one, else the
// format; "rename" numbers a repeat over the whole list.
func makeUIDLs(set UIDLSettings, uidValidity uint32, msgs []*mailbox.MessageMeta, saved map[uint32]string, rd uidlReader) []string {
	out := make([]string, len(msgs))
	rename := set.Duplicates == "rename"
	seen := make(map[string]int)
	for i, m := range msgs {
		u := formatUIDL(set.Format, uidValidity, m, rd.name)
		if set.ReuseXUIDL {
			if xu := readXUIDL(rd.open, m); xu != "" {
				u = xu
			}
		} else if v, ok := saved[m.UID]; ok && v != "" {
			u = v
		}
		if rename {
			base := u
			n := seen[base]
			seen[base]++
			if n > 0 {
				u = fmt.Sprintf("%s-%d", base, n+1)
			}
		}
		out[i] = u
	}
	return out
}

// InboxUIDLs is the UIDL a POP3 session would answer for each message of the
// box's INBOX, by uid: the same list, settings and saved values the session
// reads at login, so a tool and the session never disagree.
func InboxUIDLs(box mailbox.Box, set UIDLSettings) (map[uint32]string, error) {
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		return nil, fmt.Errorf("pop3: open INBOX: %w", err)
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{})
	if err != nil {
		return nil, fmt.Errorf("pop3: list INBOX: %w", err)
	}
	var saved map[uint32]string
	if set.Save {
		if saved, err = box.POP3UIDLs(f.ID); err != nil {
			return nil, fmt.Errorf("pop3: saved uidls: %w", err)
		}
	}
	rd := uidlReader{
		open: func(m *mailbox.MessageMeta) (io.ReadCloser, error) { return box.OpenMessage("INBOX", m) },
		name: func(m *mailbox.MessageMeta) string { n, _ := box.MessagePath("INBOX", m); return n },
	}
	uidls := makeUIDLs(set, f.UIDValidity, msgs, saved, rd)
	out := make(map[uint32]string, len(msgs))
	for i, m := range msgs {
		out[m.UID] = uidls[i]
	}
	return out, nil
}

// readXUIDL reads the X-UIDL header from the raw message file.
func readXUIDL(open func(m *mailbox.MessageMeta) (io.ReadCloser, error), m *mailbox.MessageMeta) string {
	rc, err := open(m)
	if err != nil {
		return ""
	}
	defer rc.Close() //nolint:errcheck
	hdr, err := textproto.NewReader(bufio.NewReader(rc)).ReadMIMEHeader()
	if err != nil && len(hdr) == 0 {
		return ""
	}
	return hdr.Get("X-Uidl")
}

// formatUIDL formats a UIDL string from pop3_uidl_format.
func formatUIDL(format string, uidValidity uint32, m *mailbox.MessageMeta, name func(m *mailbox.MessageMeta) string) string {
	if format == "" {
		format = "%u.%v"
	}
	var b strings.Builder
	i := 0
	for i < len(format) {
		if format[i] != '%' || i+1 >= len(format) {
			b.WriteByte(format[i])
			i++
			continue
		}
		i++ // skip '%'
		mod := ""
		for i < len(format) && !isUIDLVar(format[i]) {
			mod += string(format[i])
			i++
		}
		if i >= len(format) {
			b.WriteString("%" + mod)
			break
		}
		v := format[i]
		i++
		switch v {
		case 'u':
			b.WriteString(applyNumFmt(mod, uint64(m.UID)))
		case 'v':
			b.WriteString(applyNumFmt(mod, uint64(uidValidity)))
		case 'f':
			b.WriteString(name(m))
		case 'g':
			b.WriteString(hex.EncodeToString(m.GUID[:]))
		case 'm':
			h := md5.Sum([]byte(name(m)))
			b.WriteString(hex.EncodeToString(h[:]))
		default:
			b.WriteByte('%')
			b.WriteString(mod)
			b.WriteByte(v)
		}
	}
	return b.String()
}

func isUIDLVar(c byte) bool {
	return c == 'u' || c == 'v' || c == 'f' || c == 'g' || c == 'm'
}

func applyNumFmt(mod string, val uint64) string {
	if mod == "" || mod == "d" {
		return strconv.FormatUint(val, 10)
	}
	return fmt.Sprintf("%"+mod, val)
}
