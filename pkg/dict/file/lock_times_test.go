package file

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/filelock"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// A writer waits dict_service.dict_file_lock_wait for a file another holder
// keeps.
func TestTheWriteLockWaitsTheConfiguredTime(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.DictFileWait = 300 * time.Millisecond })
	s := &store{path: filepath.Join(t.TempDir(), "dict.json"), rows: map[string]row{}}
	h, err := filelock.Take(s.path+".lock", s.method, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release() //nolint:errcheck
	start := time.Now()
	err = s.withWriteLock(func() error { return nil })
	if took := time.Since(start); err == nil || took < 150*time.Millisecond || took > 2*time.Second {
		t.Errorf("a held file: %v after %v, want refused after about the configured 300ms", err, took)
	}
}
