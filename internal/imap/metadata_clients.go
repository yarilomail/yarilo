package imap

import (
	"net/netip"
	"strings"

	imaplib "github.com/emersion/go-imap/v2"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// metadataOpenEntryName is the one METADATA entry a client without METADATA
// still reaches, as in the reference: a folder's /private/specialuse.
const metadataOpenEntryName = "/private/specialuse"

// errMetadataNotOffered answers a client without METADATA that names an entry
// other than metadataOpenEntryName.
var errMetadataNotOffered = &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Generic mailbox attributes not enabled"}

// metadataForClient reports whether a client at addr is offered METADATA.
func (s *Server) metadataForClient(addr string) bool {
	if s.opts.MetadataOffForClients {
		return false
	}
	if len(s.opts.MetadataNetworks) == 0 {
		return true
	}
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range s.opts.MetadataNetworks {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// MetadataAvailable tells the server whether to list METADATA in
// CAPABILITY for this client.
func (s *session) MetadataAvailable() bool { return s.metadataOn }

func metadataOpenEntry(folder, entry string) bool {
	return folder != "" && strings.EqualFold(entry, metadataOpenEntryName)
}

// getOpenMetadata is GETMETADATA for a client without METADATA. The open
// entry is read as for any client. Another entry is NO when asked for alone;
// with DEPTH it is left out, so the scope that holds the open entry still
// answers with it.
func (s *session) getOpenMetadata(h *nsHandle, folder string, guid [16]byte, entries []string,
	depth imaplib.GetMetadataDepth, maxSize *uint32, out map[string]*[]byte) (*imaplib.GetMetadataData, error) {
	for _, entry := range entries {
		name := entry
		if !metadataOpenEntry(folder, entry) {
			if depth == imaplib.GetMetadataDepthZero {
				return nil, errMetadataNotOffered
			}
			if folder == "" || !metadataEntryHolds(entry, metadataOpenEntryName) {
				continue
			}
			name = metadataOpenEntryName
		}
		scope, attrName, err := mailbox.ParseAttrEntry(name)
		if err != nil {
			return nil, &imaplib.Error{Type: imaplib.StatusResponseTypeBad, Text: err.Error()}
		}
		if err := s.collectMetadata(h, folder, guid, scope, attrName, name, imaplib.GetMetadataDepthZero, maxSize, out); err != nil {
			return nil, err
		}
	}
	return &imaplib.GetMetadataData{Mailbox: folder, Entries: out}, nil
}

// metadataEntryHolds reports whether entry is a parent of child: a scope root
// or an entry whose subtree child sits in.
func metadataEntryHolds(entry, child string) bool {
	e := strings.ToLower(strings.TrimSuffix(entry, "/")) + "/"
	return strings.HasPrefix(strings.ToLower(child), e)
}

// specialUseAttrName is /private/specialuse below its scope.
const specialUseAttrName = "specialuse"

// errSpecialUseReadOnly answers SETMETADATA on /private/specialuse, as the
// reference does: the entry shows the folder's SPECIAL-USE, which CREATE
// (USE ...) and the configuration set, never METADATA.
var errSpecialUseReadOnly = &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "The /private/specialuse attribute cannot be changed"}

// isSpecialUseEntry reports whether scope and attrName on folder are
// /private/specialuse, which a folder answers from its SPECIAL-USE.
func isSpecialUseEntry(folder string, scope mailbox.AttrScope, attrName string) bool {
	return folder != "" && scope == mailbox.AttrPrivate && strings.EqualFold(attrName, specialUseAttrName)
}

// putSpecialUse adds folder's SPECIAL-USE to out under entry, the value LIST
// shows; a folder without one adds nothing.
func (s *session) putSpecialUse(folder, entry string, maxSize *uint32, out map[string]*[]byte) {
	if s.specialUse == nil {
		return
	}
	h, rel, err := s.dispatch(folder)
	if err != nil || h != s.primary {
		return
	}
	attr := s.specialUse.Attrs()[rel]
	if attr == "" {
		return
	}
	v := []byte(attr)
	if maxSize == nil || uint32(len(v)) <= *maxSize {
		out[entry] = &v
	}
}
