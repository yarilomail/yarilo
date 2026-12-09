package mailcrypt

import (
	"fmt"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

// ReferenceFolder is one folder's keys from the reference's store, for
// ImportReference: Dir is the folder's directory, where its key file lives.
type ReferenceFolder struct {
	Dir     string
	Keys    map[string]string // private key attributes by key id
	Publics map[string]string // public key attributes by key id
	Copies  []ReferenceCopy
}

// ReferenceCopy is a reader's copy of a folder key; Grantee "" is anyone's.
type ReferenceCopy struct {
	Grantee, KeyID, Value string
}

// ImportReport counts what ImportReference did.
type ImportReport struct {
	UserKeys int `json:"user_keys"`
	// PasswordKeys are user keys the reference protected with a password:
	// imported as they are, they open only in a session under user_key:
	// password; under any other the user's mail answers locked.
	PasswordKeys int `json:"password_keys"`
	// SkippedNone are user keys the reference kept unwrapped, which neither
	// the METADATA dict (user_key: none) nor the server key could take.
	SkippedNone int `json:"skipped_none"`
	FolderKeys  int `json:"folder_keys"`
	Copies      int `json:"copies"`
	// Refused are values the parser does not read (a curve or version
	// yarilo does not read, a damaged value), by key id.
	Refused []string `json:"refused,omitempty"`
}

// ImportReference writes the reference's keys of one user into our key
// files, marked as the reference's and kept as it wrote them (§14.2,
// §14.13). The user gets a key of ours first under user_key: server and
// none, so the folders open; under password the first login makes it. A
// key already there is not written twice. The caller holds the owner's
// thread lock.
func (r *Ring) ImportReference(ref FolderRef, userKeys map[string]string, folders []ReferenceFolder) (ImportReport, error) {
	var rep ImportReport
	if r.o.UserKey != "password" {
		if err := r.EnsureUserKey(ref); err != nil {
			return rep, err
		}
	}
	u, err := r.readUsers(ref)
	if err != nil {
		return rep, err
	}
	if u == nil {
		u = &keyfile.User{}
	}
	changed := false
	for id, value := range userKeys {
		a, err := refstream.ParseKeyAttr(value)
		if err != nil {
			rep.Refused = append(rep.Refused, id+": "+err.Error())
			continue
		}
		k := keyfile.UserKey{Public: a.ID, Private: value}
		switch a.Protection {
		case refstream.ProtectPassword:
			k.Protection = "password"
			rep.PasswordKeys++
		case refstream.ProtectKey:
			k.Protection = "key"
		case refstream.ProtectNone:
			switch {
			case r.o.UserKey == "none":
				k.Protection = "none"
			case r.o.ServerRecipient != nil:
				if k.Private, err = keyfile.WrapText(value, r.o.ServerRecipient); err != nil {
					return rep, err
				}
				k.Protection = "server"
			default:
				rep.SkippedNone++
				continue
			}
		}
		if u.AddReference(k) {
			rep.UserKeys++
			changed = true
		}
	}
	if changed {
		if err := r.writeUsers(ref, u); err != nil {
			return rep, err
		}
		r.forget(ref)
	}
	for _, fo := range folders {
		n, c, refused, err := r.importFolder(fo)
		rep.FolderKeys += n
		rep.Copies += c
		rep.Refused = append(rep.Refused, refused...)
		if err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func (r *Ring) importFolder(fo ReferenceFolder) (keys, copies int, refused []string, err error) {
	f, err := keyfile.ReadFolder(fo.Dir)
	if err != nil {
		return 0, 0, nil, err
	}
	if f == nil {
		f = &keyfile.Folder{}
	}
	for id, value := range fo.Keys {
		a, err := refstream.ParseKeyAttr(value)
		if err != nil {
			refused = append(refused, id+": "+err.Error())
			continue
		}
		if a.Protection != refstream.ProtectKey {
			refused = append(refused, fmt.Sprintf("%s: a folder key under protection %s", id, a.Protection))
			continue
		}
		if f.AddReference(keyfile.FolderKey{ID: a.ID, Public: fo.Publics[id], Private: value, User: a.WrapID}) {
			keys++
		}
	}
	for _, c := range fo.Copies {
		a, err := refstream.ParseKeyAttr(c.Value)
		if err != nil {
			refused = append(refused, c.KeyID+": "+err.Error())
			continue
		}
		sh := keyfile.Share{Grantee: c.Grantee, Key: a.ID, Wrap: keyfile.WrapUser, Private: c.Value, User: a.WrapID}
		if c.Grantee == "" {
			if a.Protection != refstream.ProtectNone {
				refused = append(refused, c.KeyID+": an anyone copy that is wrapped")
				continue
			}
			sh.Grantee, sh.Wrap, sh.User = "anyone", WrapNone, ""
		}
		if f.AddReferenceShare(sh) {
			copies++
		}
	}
	if keys == 0 && copies == 0 {
		return 0, 0, refused, nil
	}
	if err := keyfile.WriteFolder(fo.Dir, f); err != nil {
		return 0, 0, refused, err
	}
	r.mu.Lock()
	r.folders.remove(fo.Dir)
	r.mu.Unlock()
	return keys, copies, refused, nil
}
