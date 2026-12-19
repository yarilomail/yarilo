package backendapi

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/userstate/subs"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A folder -d deleted in a namespace that keeps no subscriptions of its own
// loses its row in the personal file, under the namespace's prefix; one in a
// namespace that keeps them loses it in its own.
func TestExpungeUnsubscribeFindsTheFileThatKeepsTheRow(t *testing.T) {
	info := &mailbox.UserInfo{Username: newUser, Home: t.TempDir()}
	personal := &nsBundle{spec: config.NamespaceConfig{Type: "personal", Prefix: "", Separator: "/"}, info: info}
	no := false
	// subscriptions: false hands the namespace's rows to the personal file.
	shared := &nsBundle{spec: config.NamespaceConfig{Type: "shared", Prefix: "Public/", Separator: "/", Subscriptions: &no}, info: info}
	own := &nsBundle{spec: config.NamespaceConfig{Type: "public", Prefix: "Pub/", Separator: "/"}, info: info}
	uc := &userContext{username: newUser, info: info, handles: map[string]*nsBundle{"personal": personal}}
	file := subs.New(personal.folderControlRoot(), subsFileFor(personal.spec), newUser, "", nil)
	for _, row := range []string{"Public/News", "Mine"} {
		if err := file.Add(row); err != nil {
			t.Fatal(err)
		}
	}
	ops := mailops.New(mailops.Config{}, nil, info)
	if err := (&expungeStream{s: &Server{}, uc: uc, bundle: shared, ops: ops}).unsubscribe("News"); err != nil {
		t.Fatalf("shared: %v", err)
	}
	if err := (&expungeStream{s: &Server{}, uc: uc, bundle: personal, ops: ops}).unsubscribe("Mine"); err != nil {
		t.Fatalf("personal: %v", err)
	}
	ownFile := subs.New(own.folderControlRoot(), subsFileFor(own.spec), newUser, "", nil)
	if err := ownFile.Add("Board"); err != nil {
		t.Fatal(err)
	}
	if err := (&expungeStream{s: &Server{}, uc: uc, bundle: own, ops: ops}).unsubscribe("Board"); err != nil {
		t.Fatalf("own file: %v", err)
	}
	if rows, _ := ownFile.Snapshot(); len(rows) != 0 {
		t.Errorf("the namespace's own file keeps %v", rows)
	}
	left, err := file.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("rows left %v, want none", left)
	}
	// No personal handle: nothing to remove, and no error.
	if err := (&expungeStream{s: &Server{}, uc: &userContext{info: info, handles: map[string]*nsBundle{}}, bundle: shared, ops: ops}).unsubscribe("News"); err != nil {
		t.Errorf("without a personal namespace: %v", err)
	}
}
