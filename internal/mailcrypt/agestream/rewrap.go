package agestream

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"filippo.io/age"
	"golang.org/x/crypto/hkdf"
)

// The header grammar of age-encryption.org/v1, as filippo.io/age writes it;
// the library does not export its header code (MAILCRYPT §14.5).
const (
	stanzaPrefix   = "-> "
	footerPrefix   = "---"
	columnsPerLine = 64
)

var b64 = base64.RawStdEncoding.Strict()

// ErrNoFileKey is a header none of the given identities opens.
var ErrNoFileKey = errors.New("agestream: no identity opens the header")

// ErrHeaderMAC is a header whose MAC does not match its file key: a header the
// library's own read would refuse is not copied either.
var ErrHeaderMAC = errors.New("agestream: header MAC does not match")

// Rewrap copies an age file from src to dst with its file key wrapped to
// recipients instead: the header is written anew with its MAC, and the payload
// (nonce and chunks) is copied byte for byte. The payload is keyed by
// HKDF(file key, nonce) alone, so it stays valid under the new header. ids
// open the old header.
func Rewrap(dst io.Writer, src io.Reader, ids []age.Identity, recipients ...age.Recipient) error {
	if len(recipients) == 0 {
		return ErrNoRecipient
	}
	br := bufio.NewReader(src)
	h, err := readHeader(br)
	if err != nil {
		return err
	}
	fileKey, err := unwrap(h.stanzas, ids)
	if err != nil {
		return err
	}
	// As age does: the MAC is checked before the file key is used, and before
	// anything is written.
	want, err := headerMAC(fileKey, h.upToFooter)
	if err != nil {
		return err
	}
	if !hmac.Equal(want, h.mac) {
		return ErrHeaderMAC
	}
	var fresh []*age.Stanza
	for _, r := range recipients {
		s, err := r.Wrap(fileKey)
		if err != nil {
			return fmt.Errorf("agestream/rewrap: wrap: %w", err)
		}
		fresh = append(fresh, s...)
	}
	var hdr bytes.Buffer
	hdr.Write(Magic)
	for _, s := range fresh {
		if err := writeStanza(&hdr, s); err != nil {
			return err
		}
	}
	hdr.WriteString(footerPrefix)
	mac, err := headerMAC(fileKey, hdr.Bytes())
	if err != nil {
		return err
	}
	fmt.Fprintf(&hdr, " %s\n", b64.EncodeToString(mac))
	if _, err := dst.Write(hdr.Bytes()); err != nil {
		return err
	}
	_, err = io.Copy(dst, br)
	return err
}

func unwrap(stanzas []*age.Stanza, ids []age.Identity) ([]byte, error) {
	for _, id := range ids {
		key, err := id.Unwrap(stanzas)
		if err == nil {
			return key, nil
		}
		if !errors.Is(err, age.ErrIncorrectIdentity) {
			return nil, fmt.Errorf("agestream/rewrap: unwrap: %w", err)
		}
	}
	return nil, ErrNoFileKey
}

// headerMAC is age's: HMAC-SHA256 under HKDF(file key, "header") over the
// header up to and including "---".
func headerMAC(fileKey, upToFooter []byte) ([]byte, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, fileKey, nil, []byte("header")), key); err != nil {
		return nil, err
	}
	h := hmac.New(sha256.New, key)
	h.Write(upToFooter)
	return h.Sum(nil), nil
}

// header is a parsed age header: its stanzas, its bytes up to and including
// "---" (what the MAC covers) and the MAC.
type header struct {
	stanzas    []*age.Stanza
	upToFooter []byte
	mac        []byte
}

// readHeader reads the header and leaves br at the payload. It is as strict as
// the library's parser: a body line is 64 columns, the last one shorter.
func readHeader(br *bufio.Reader) (*header, error) {
	var raw bytes.Buffer
	line, err := br.ReadString('\n')
	if err != nil || line != string(Magic) {
		return nil, fmt.Errorf("agestream/rewrap: not an age file")
	}
	raw.WriteString(line)
	h := &header{}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("agestream/rewrap: header: %w", err)
		}
		if strings.HasPrefix(line, footerPrefix+" ") {
			raw.WriteString(footerPrefix)
			mac, err := b64.DecodeString(strings.TrimSuffix(line[len(footerPrefix)+1:], "\n"))
			if err != nil || len(mac) != sha256.Size {
				return nil, fmt.Errorf("agestream/rewrap: header MAC line")
			}
			h.upToFooter, h.mac = raw.Bytes(), mac
			return h, nil
		}
		if !strings.HasPrefix(line, stanzaPrefix) {
			return nil, fmt.Errorf("agestream/rewrap: header line %q", line)
		}
		raw.WriteString(line)
		f := strings.Fields(strings.TrimSuffix(line[len(stanzaPrefix):], "\n"))
		if len(f) == 0 {
			return nil, fmt.Errorf("agestream/rewrap: empty stanza")
		}
		s := &age.Stanza{Type: f[0], Args: f[1:]}
		var body strings.Builder
		for {
			bl, err := br.ReadString('\n')
			if err != nil {
				return nil, fmt.Errorf("agestream/rewrap: stanza body: %w", err)
			}
			raw.WriteString(bl)
			bl = strings.TrimSuffix(bl, "\n")
			if len(bl) > columnsPerLine {
				return nil, fmt.Errorf("agestream/rewrap: stanza body line of %d columns", len(bl))
			}
			body.WriteString(bl)
			if len(bl) < columnsPerLine {
				break
			}
		}
		if s.Body, err = b64.DecodeString(body.String()); err != nil {
			return nil, fmt.Errorf("agestream/rewrap: stanza body: %w", err)
		}
		h.stanzas = append(h.stanzas, s)
	}
}

// writeStanza writes s as age does: its line, then the body in base64 lines
// of 64 columns, the last one shorter and possibly empty.
func writeStanza(w *bytes.Buffer, s *age.Stanza) error {
	w.WriteString(stanzaPrefix + s.Type)
	for _, a := range s.Args {
		w.WriteString(" " + a)
	}
	w.WriteString("\n")
	enc := b64.EncodeToString(s.Body)
	for len(enc) >= columnsPerLine {
		w.WriteString(enc[:columnsPerLine] + "\n")
		enc = enc[columnsPerLine:]
	}
	w.WriteString(enc + "\n")
	return nil
}
