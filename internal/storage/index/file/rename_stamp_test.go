package file

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func renameStampExt(t *testing.T, h *userHandle, folderID uint64) (hdr uint32, rec, align uint16) {
	t.Helper()
	if err := h.ui.withFolderHeaderUnlocked(folderID, func(fs *folderState) error {
		if e := findExt(fs.file.Extensions, extNameRenameStamp); e != nil {
			hdr, rec, align = e.HdrSize, e.RecordSize, e.RecordAlign
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return hdr, rec, align
}

// The stamp is the reference's last-rename-stamp, registered (4, 0, 4): the
// first one writes the base, a later one is a journalled header update, the
// same value writes nothing, and a new open reads the last one.
func TestARenameStampIsKeptInTheReferenceLayout(t *testing.T) {
	home := t.TempDir()
	h, f := openHandle(t, home)
	if _, ok := h.RenameStamp(f.ID); ok {
		t.Fatal("a folder never renamed reads a stamp")
	}
	if err := h.SetRenameStamp(f.ID, 1000); err != nil {
		t.Fatal(err)
	}
	if hdr, rec, align := renameStampExt(t, h, f.ID); hdr != 4 || rec != 0 || align != 4 {
		t.Errorf("registered (%d, %d, %d), want the reference's (4, 0, 4)", hdr, rec, align)
	}
	if err := h.SetRenameStamp(f.ID, 2000); err != nil {
		t.Fatal(err)
	}
	_, log1, err := h.ui.JournalSizes(f.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.SetRenameStamp(f.ID, 2000); err != nil {
		t.Fatal(err)
	}
	if _, log2, _ := h.ui.JournalSizes(f.ID); log2 != log1 {
		t.Errorf("the same stamp grew the log from %d to %d", log1, log2)
	}
	if log1 <= 0 {
		t.Errorf("the second stamp left no journal (%d): it rewrote the base", log1)
	}
	again, f2 := openHandle(t, home)
	if at, ok := again.RenameStamp(f2.ID); !ok || at != 2000 {
		t.Errorf("a new open reads %d %v, want 2000", at, ok)
	}
}

// A rebuild replaces the records and keeps the header's stamp, as the
// reference's rebuild preserves it.
func TestARenameStampOutlivesARebuild(t *testing.T) {
	home := t.TempDir()
	h, f := openHandle(t, home)
	fillFolder(t, h, f.ID, 3)
	if err := h.SetRenameStamp(f.ID, 1234); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ResetFolder(f.ID, []*mailbox.MessageMeta{{UID: 2, Size: 1}}); err != nil {
		t.Fatal(err)
	}
	again, f2 := openHandle(t, home)
	if at, ok := again.RenameStamp(f2.ID); !ok || at != 1234 {
		t.Errorf("after the rebuild the stamp reads %d %v, want 1234", at, ok)
	}
}

// A stamp in the extension as another writer of this layout registered it is
// read as ours.
func TestAStampWrittenByTheReferenceIsRead(t *testing.T) {
	home := t.TempDir()
	h, f := openHandle(t, home)
	if err := h.ui.withFolderSite(f.ID, lockSiteTestWrite, func(fs *folderState) error {
		if err := fs.file.AddHeaderExtension("last-rename-stamp", []byte{0x10, 0x27, 0, 0}, 4, fs.file.Header.UIDValidity); err != nil {
			return err
		}
		return fs.flush()
	}); err != nil {
		t.Fatal(err)
	}
	again, f2 := openHandle(t, home)
	if at, ok := again.RenameStamp(f2.ID); !ok || at != 10000 {
		t.Errorf("the reference's stamp reads %d %v, want 10000", at, ok)
	}
}

// The oldest read answers the first records by uid and stops there.
func TestTheOldestReadAnswersTheFirstRecords(t *testing.T) {
	h, f := openHandle(t, t.TempDir())
	fillFolder(t, h, f.ID, 300)
	expungeUIDs(t, h, f.ID, 1, 3)
	got, err := h.OldestMessages(f.ID, 3)
	if err != nil {
		t.Fatal(err)
	}
	if u := uidsOf(got); len(u) != 3 || u[0] != 2 || u[1] != 4 || u[2] != 5 {
		t.Errorf("the oldest three are %v, want [2 4 5]", u)
	}
	all, err := h.OldestMessages(f.ID, 1000)
	if err != nil || len(all) != 298 {
		t.Errorf("more than the folder holds answers %d (%v), want 298", len(all), err)
	}
}
