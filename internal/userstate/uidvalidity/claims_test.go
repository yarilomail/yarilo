package uidvalidity_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/userstate/uidvalidity"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

const owner = "test/1/u1@example.com/s"

func locker(t *testing.T) locks.Locker {
	t.Helper()
	dir, err := os.MkdirTemp("", "yl-uv") // a socket path must be short
	if err != nil {
		t.Fatal(err)
	}
	backend := locks.NewMemoryBackend()
	srv := locks.NewServer(backend, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	ln, err := locks.ListenUnix(dir + "/l")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, ln); close(done) }()
	c, err := locks.NewClient(ctx, locks.DialUnix(dir+"/l"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.Close()
		srv.Close()
		cancel()
		<-done
		_ = backend.Close()
		_ = os.RemoveAll(dir)
	})
	return c
}

func put(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// One folder made clears what the older ones left, and nothing else (#3146).
func TestOneValueClearsThePile(t *testing.T) {
	const c, l = uidvalidity.FileName, uidvalidity.LegacyFileName
	for name, tc := range map[string]struct {
		lk   locks.Locker
		have []string
		want []string
	}{
		"under the lock": {
			locker(t),
			[]string{c + ".6b380001", c + ".6b380002", c + ".6b380100", l + ".6b380003"},
			[]string{c, c + ".6b380101"},
		},
		"other files": {
			locker(t),
			[]string{c + ".6b380001", c + ".tmp.1234", c + ".1234", c + ".zzzzzzzz", "yarilo-uidlist"},
			[]string{"yarilo-uidlist", c, c + ".1234", c + ".6b380002", c + ".tmp.1234", c + ".zzzzzzzz"},
		},
		// A slow allocator could claim a deleted one again.
		"no lock": {
			nil,
			[]string{c + ".6b380001", c + ".6b380002"},
			[]string{c, c + ".6b380001", c + ".6b380002", c + ".6b380003"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tc.have {
				put(t, dir, f, "")
			}
			if _, err := uidvalidity.New(dir, "u1@example.com", owner, tc.lk).Next(1000); err != nil {
				t.Fatal(err)
			}
			got := names(t, dir)
			slices.Sort(tc.want)
			if !slices.Equal(got, tc.want) {
				t.Errorf("left %v, want %v", got, tc.want)
			}
		})
	}
}

// The value comes after the higher of the counter and the files, whatever
// state the counter is in, and never from a clock that is below them.
func TestAValueStartsFromTheHigherOfCounterAndFiles(t *testing.T) {
	const c, l = uidvalidity.FileName, uidvalidity.LegacyFileName
	for name, tc := range map[string]struct {
		counter string
		files   []string
		want    uint32
	}{
		"counter too low":       {"6b380001", []string{c + ".6b380005"}, 0x6b380006},
		"counter higher":        {"6b380009", []string{c + ".6b380005"}, 0x6b38000a},
		"counter not parsed":    {"?", []string{c + ".6b380005"}, 0x6b380006},
		"counter empty":         {"", []string{c + ".6b380005"}, 0x6b380006},
		"no counter":            {"-", []string{c + ".6b380005"}, 0x6b380006},
		"file of the reference": {"-", []string{l + ".6b380005"}, 0x6b380006},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.counter != "-" {
				put(t, dir, c, tc.counter)
			}
			for _, f := range tc.files {
				put(t, dir, f, "")
			}
			a := uidvalidity.New(dir, "u1@example.com", owner, locker(t))
			for i := range uint32(3) {
				if got, err := a.Next(1000); err != nil || got != tc.want+i {
					t.Fatalf("value %d: %#x, %v, want %#x", i, got, err, tc.want+i)
				}
			}
		})
	}
}

// Without the file names a counter that is too low would pass unseen.
func TestADirectoryThatCannotBeListedGivesNoValue(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists any directory")
	}
	dir := t.TempDir()
	put(t, dir, uidvalidity.FileName, "6b380001")
	if err := os.Chmod(dir, 0o300); err != nil { //nolint:gosec // a directory needs the execute bit
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // as above
	if v, err := uidvalidity.New(dir, "u1@example.com", owner, nil).Next(1000); err == nil {
		t.Errorf("gave %#x", v)
	}
}

// With the files deleted under the lock, and with no lock and none deleted,
// no value is given twice.
func TestAllocatorsInParallelShareNoValue(t *testing.T) {
	for name, lk := range map[string]locks.Locker{"lock": locker(t), "no lock": nil} {
		dir := t.TempDir()
		var (
			mu   sync.Mutex
			seen = map[uint32]bool{}
			wg   sync.WaitGroup
		)
		for i := range 8 {
			wg.Go(func() {
				a := uidvalidity.New(dir, "u1@example.com", fmt.Sprintf("test/%d/u1@example.com/s", i), lk)
				for range 5 {
					v, err := a.Next(1788252508)
					mu.Lock()
					if err != nil || seen[v] {
						t.Errorf("%s: %d again, or %v", name, v, err)
					}
					seen[v] = true
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if want := map[bool]int{true: 2, false: 41}[lk != nil]; len(names(t, dir)) != want {
			t.Errorf("%s: %d files, want %d", name, len(names(t, dir)), want)
		}
	}
}
