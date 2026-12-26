package imap

import (
	"log/slog"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
)

// COMPRESS=DEFLATE (RFC 4978): the login pod in front of this session
// compresses and answers the command; this server parses it and tells the
// login pod over the multiplexed stream's side channel. It keeps no
// compression state: whether compression is on is known only where it runs,
// so a second COMPRESS is handed over too and refused there.

// CompressAvailable offers the command on a multiplexed stream only: a plain
// one has nobody to compress.
func (s *session) CompressAvailable() bool {
	return s.mux != nil && s.srv.opts.CompressDeflate
}

// Compress hands a checked COMPRESS DEFLATE to the login pod, which answers
// the tag.
func (s *session) Compress(tag, _ string) error {
	s.compressHanded.Store(true)
	return s.mux.Control(loginproto.ControlCompress + " " + tag)
}

// taggedResponseWritten tells the login pod a tagged reply has ended: it
// resets the dictionary there and, when it resumes sessions, takes the
// command off its list after the snapshot the reply left. Only such a login
// pod reads the tag.
func (s *session) taggedResponseWritten(tag string) {
	msg := loginproto.ControlTagged
	if s.snap.on {
		s.sendSnapshot()
		msg += " " + tag
	} else if !s.compressHanded.Load() {
		return
	}
	if err := s.mux.Control(msg); err != nil {
		slog.Debug("imap: tagged-reply marker not sent", "user", s.username(), "err", err)
	}
}
