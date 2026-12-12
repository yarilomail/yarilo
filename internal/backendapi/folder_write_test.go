package backendapi

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/foldercounts"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/userstate/folders"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func TestFolderCreate_HappyPath(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"

	// Bootstrap user home + INBOX so the namespace bundle exists.
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})

	status, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Archive"})
	if status != 200 {
		t.Fatalf("create status=%d body=%s", status, body)
	}

	_, body = doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})
	var listResp struct {
		Folders []string `json:"folders"`
	}
	decodeJSONBody(t, body, &listResp)
	if !containsString(listResp.Folders, "Archive") {
		t.Errorf("folder Archive not in list: %v", listResp.Folders)
	}
}

func TestFolderCreate_DuplicateReturnsConflict(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})

	// INBOX is created by maildir Init - second create should 409.
	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "INBOX"})
	if status != http.StatusConflict {
		t.Errorf("duplicate create status=%d, want 409", status)
	}
}

func TestFolderCreate_RejectsMissingFolder(t *testing.T) {
	ts, _ := storageTestServer(t)
	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": "alice@example.com"})
	if status != http.StatusBadRequest {
		t.Errorf("status=%d, want 400 on missing folder", status)
	}
}

func TestFolderCreate_SpecialUsePersisted(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})

	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Junk", "special_use": `\Junk`})
	if status != 200 {
		t.Fatalf("create status=%d", status)
	}
	_, body := doJSON(t, ts, http.MethodPost, "/api/backend/specialuse/get", "",
		map[string]any{"user": user, "folder": "Junk"})
	var getResp struct {
		Attr   string `json:"attr"`
		Source string `json:"source"`
	}
	decodeJSONBody(t, body, &getResp)
	if getResp.Source != "override" || getResp.Attr != `\Junk` {
		t.Errorf("specialuse after create: source=%q attr=%q", getResp.Source, getResp.Attr)
	}
}

func TestFolderDelete_HappyPath(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Temp"})

	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/delete", "",
		map[string]any{"user": user, "folder": "Temp"})
	if status != 200 {
		t.Errorf("delete status=%d", status)
	}

	_, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})
	var listResp struct {
		Folders []string `json:"folders"`
	}
	decodeJSONBody(t, body, &listResp)
	if containsString(listResp.Folders, "Temp") {
		t.Errorf("folder Temp still present after delete: %v", listResp.Folders)
	}
}

func TestFolderDelete_MissingFolder404(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})

	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/delete", "",
		map[string]any{"user": user, "folder": "Ghost"})
	if status != http.StatusNotFound {
		t.Errorf("status=%d, want 404 on missing folder", status)
	}
}

func TestFolderDelete_RemovesACLState(t *testing.T) {
	ts, root := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Shared"})

	// Seed a yarilo-acl on the new folder so we can confirm the
	// delete drops it. ACL/index state is Home-rooted (independent of the
	// maildir MailPath), so the per-folder index dir is created here.
	folderDir := filepath.Join(maildirHome(root, user), ".Shared")
	if err := os.MkdirAll(folderDir, 0o700); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(folderDir, "yarilo-acl"), []byte("user=bob lr\n"), 0o600); err != nil {
		t.Fatalf("seed acl: %v", err)
	}
	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/delete", "",
		map[string]any{"user": user, "folder": "Shared"})
	if status != 200 {
		t.Fatalf("delete status=%d", status)
	}
	if _, err := os.Stat(filepath.Join(folderDir, "yarilo-acl")); !os.IsNotExist(err) {
		t.Errorf("yarilo-acl survived folder delete: err=%v", err)
	}
}

func TestFolderRename_HappyPath(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Old"})

	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/rename", "",
		map[string]any{"user": user, "old_folder": "Old", "new_folder": "New"})
	if status != 200 {
		t.Errorf("rename status=%d", status)
	}

	_, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})
	var listResp struct {
		Folders []string `json:"folders"`
	}
	decodeJSONBody(t, body, &listResp)
	if containsString(listResp.Folders, "Old") {
		t.Errorf("Old still present: %v", listResp.Folders)
	}
	if !containsString(listResp.Folders, "New") {
		t.Errorf("New missing: %v", listResp.Folders)
	}
}

func TestFolderRename_RejectsINBOX(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})

	status, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/rename", "",
		map[string]any{"user": user, "old_folder": "INBOX", "new_folder": "Moved"})
	if status != http.StatusBadRequest {
		t.Errorf("status=%d, want 400 for INBOX rename: body=%s", status, body)
	}
}

func TestFolderRename_DestExistsConflict(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Src"})
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Dst"})

	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/rename", "",
		map[string]any{"user": user, "old_folder": "Src", "new_folder": "Dst"})
	if status != http.StatusConflict {
		t.Errorf("status=%d, want 409 when dest exists", status)
	}
}

func TestFolderRename_MovesACLState(t *testing.T) {
	ts, root := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Src"})

	srcDir := filepath.Join(maildirHome(root, user), ".Src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "yarilo-acl"), []byte("user=bob lr\n"), 0o600); err != nil {
		t.Fatalf("seed acl: %v", err)
	}

	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/rename", "",
		map[string]any{"user": user, "old_folder": "Src", "new_folder": "Dst"})
	if status != 200 {
		t.Fatalf("rename status=%d", status)
	}
	dstACL := filepath.Join(maildirHome(root, user), ".Dst", "yarilo-acl")
	if _, err := os.Stat(dstACL); err != nil {
		t.Errorf("yarilo-acl missing at new path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(srcDir, "yarilo-acl")); !os.IsNotExist(err) {
		t.Errorf("yarilo-acl still present at old path: err=%v", err)
	}
}

func TestFolderExpunge_NoOpOnEmptyMailbox(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})

	status, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/expunge", "",
		map[string]any{"user": user, "folder": "INBOX"})
	if status != 200 {
		t.Fatalf("expunge status=%d", status)
	}
	var resp struct {
		Count    int      `json:"count"`
		Expunged []uint32 `json:"expunged"`
	}
	decodeJSONBody(t, body, &resp)
	if resp.Count != 0 {
		t.Errorf("count=%d, want 0 on empty mailbox", resp.Count)
	}
}

func TestFolderExpunge_MissingFolder404(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})

	status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/expunge", "",
		map[string]any{"user": user, "folder": "Ghost"})
	if status != http.StatusNotFound {
		t.Errorf("status=%d, want 404", status)
	}
}

func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// The admin path must refuse to delete INBOX for the same reason its Rename
// sibling does: on maildir INBOX is the mail root, so the call destroys the
// account rather than a folder (#1063).
//
// The surviving mailbox is asserted through the API rather than by looking for
// a "cur" directory anywhere under the root -- other users and the index carry
// one, so that check stayed green while the root was gone.
func TestFolderDelete_RejectsINBOX(t *testing.T) {
	ts, _ := storageTestServer(t)
	const user = "alice@example.com"
	materialiseHome(t, ts, user)

	for _, name := range []string{"INBOX", "inbox"} {
		status, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/delete", "",
			map[string]any{"user": user, "folder": name})
		if status != http.StatusBadRequest {
			t.Errorf("delete %q: status=%d, want 400: body=%s", name, status, body)
		}
	}

	_, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "",
		map[string]any{"user": user})
	var listResp struct {
		Folders []string `json:"folders"`
	}
	decodeJSONBody(t, body, &listResp)
	if !containsString(listResp.Folders, "INBOX") {
		t.Errorf("INBOX gone after refused delete: %v", listResp.Folders)
	}
}

// With the index outside the mail, a folder deleted here and created again
// must come back new: the index and its identity go with the delete.
func TestFolderDelete_RecreatedFolderIsNew(t *testing.T) {
	ts, _ := storageTestServer(t, func(o *Options) { o.Resolver.DefaultIndexDir = "%h/index" })
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "", map[string]any{"user": user})
	guid := func() string {
		var r struct {
			GUID string `json:"guid"`
		}
		_, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/guid", "", map[string]any{"user": user, "folder": "Temp"})
		decodeJSONBody(t, body, &r)
		return r.GUID
	}
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "", map[string]any{"user": user, "folder": "Temp"})
	before := guid()
	if status, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/delete", "",
		map[string]any{"user": user, "folder": "Temp"}); status != 200 {
		t.Fatalf("delete status=%d body=%s", status, body)
	}
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "", map[string]any{"user": user, "folder": "Temp"})
	if after := guid(); before == "" || after == before {
		t.Errorf("recreated Temp has guid %q, before the delete %q; want a new one", after, before)
	}
}

// A folder made here has its index and identity before anything opens it,
// as one made over IMAP does, with the index outside the mail.
func TestFolderCreate_WritesTheIndexWithTheFolder(t *testing.T) {
	ts, root := storageTestServer(t, func(o *Options) { o.Resolver.DefaultIndexDir = "%h/index" })
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "", map[string]any{"user": user})
	if status, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Temp"}); status != 200 {
		t.Fatalf("create status=%d body=%s", status, body)
	}
	info, _ := (&mailbox.Resolver{Root: root, HomeTemplate: "%d/%n", DefaultIndexDir: "%h/index"}).UserInfo(user, "")
	info.Driver = "maildir"
	idx := file.New().OpenUser(info)
	defer idx.Close() //nolint:errcheck
	dir := idx.(interface{ IndexDirFor(string) string }).IndexDirFor("Temp")
	if _, err := os.Stat(filepath.Join(dir, file.IndexFileName)); err != nil {
		t.Errorf("no index after folder/create: %v", err)
	}
	if _, known, _ := folders.New(mailbox.ControlRoot(info), user, "", nil).UIDValidity("Temp"); !known {
		t.Error("no identity record after folder/create")
	}
}

// A folder renamed here takes its index to the new name, with the index
// outside the mail, and leaves nothing under the old one.
func TestFolderRename_MovesTheIndexWithTheFolder(t *testing.T) {
	ts, root := storageTestServer(t, func(o *Options) { o.Resolver.DefaultIndexDir = "%h/index" })
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/list", "", map[string]any{"user": user})
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "", map[string]any{"user": user, "folder": "Work"})
	if status, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/rename", "",
		map[string]any{"user": user, "old_folder": "Work", "new_folder": "Play"}); status != 200 {
		t.Fatalf("rename status=%d body=%s", status, body)
	}
	info, _ := (&mailbox.Resolver{Root: root, HomeTemplate: "%d/%n", DefaultIndexDir: "%h/index"}).UserInfo(user, "")
	info.Driver = "maildir"
	idx := file.New().OpenUser(info)
	defer idx.Close() //nolint:errcheck
	dirOf := idx.(interface{ IndexDirFor(string) string }).IndexDirFor
	if _, err := os.Stat(filepath.Join(dirOf("Play"), file.IndexFileName)); err != nil {
		t.Errorf("no index under the new name: %v", err)
	}
	if _, err := os.Stat(dirOf("Work")); !os.IsNotExist(err) {
		t.Errorf("the index directory stayed under the old name: %v", err)
	}
}

// An admin write that changes counts outside mailops drops the user's count
// summary, so the delivery counts from the indexes until rows return (#2812).
func TestFolderDelete_DropsTheCountSummary(t *testing.T) {
	ts, root := storageTestServer(t)
	const user = "alice@example.com"
	doJSON(t, ts, http.MethodPost, "/api/backend/folder/create", "",
		map[string]any{"user": user, "folder": "Temp"})
	// The store root is where the account's INBOX keeps cur/ and new/.
	var store string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Name() == "cur" && store == "" && !strings.Contains(filepath.Base(filepath.Dir(p)), ".") {
			store = filepath.Dir(p)
		}
		return nil
	})
	if store == "" {
		t.Fatal("no store root found")
	}
	summary := filepath.Join(store, foldercounts.FileName)
	if err := os.WriteFile(summary, []byte(`{"Temp":{"v":1,"m":1,"h":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/folder/delete", "",
		map[string]any{"user": user, "folder": "Temp"}); status != 200 {
		t.Fatalf("delete status=%d", status)
	}
	if _, err := os.Stat(summary); !os.IsNotExist(err) {
		t.Fatalf("the summary survived an admin delete: %v", err)
	}
}
