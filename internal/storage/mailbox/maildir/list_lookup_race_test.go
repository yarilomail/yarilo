package maildir

import (
	"strconv"
	"sync"
	"testing"
)

// Lookups that lend no map -- UIDFor and Scan -- run beside a writer adding
// rows to the same folder's list. The cache changes a map it did not lend in
// place, so a lookup that read the map outside the cache's lock, even for its
// row count, is a data race the detector reports (#2941).
func TestListLookupsThatLendNothingHoldBesideAWriter(t *testing.T) {
	box, _ := newBox(t, "u@x.com")
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	first := saveAndRecord(t, box, "INBOX", "From: a@b\r\n\r\nfirst\r\n", 1, nil)

	const rows = 200
	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(stop)
		for uid := uint32(2); uid < rows+2; uid++ {
			body := "From: a@b\r\n\r\n" + strconv.Itoa(int(uid)) + "\r\n"
			if _, err := saveAndRecordErr(box, "INBOX", body, uid); err != nil {
				errs <- err
				return
			}
		}
	}()
	lookups := func(look func() error) {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := look(); err != nil {
				select {
				case errs <- err:
				default:
				}
				return
			}
		}
	}
	for i := 0; i < 2; i++ {
		wg.Add(2)
		go lookups(func() error {
			if uid, ok := box.UIDFor("INBOX", first); !ok || uid != 1 {
				t.Errorf("UIDFor the first message answered %d %v, want 1 true", uid, ok)
			}
			return nil
		})
		go lookups(func() error {
			_, err := box.Scan("INBOX")
			return err
		})
	}
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}
	if uid, ok := box.UIDFor("INBOX", first); !ok || uid != 1 {
		t.Errorf("after the writer, UIDFor answered %d %v, want 1 true", uid, ok)
	}
}
