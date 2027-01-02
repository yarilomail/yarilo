// Command storecheck compares what a backend answers about the test accounts
// with the files on the disk and with the mail a client reads; see
// hack/stand/store-check.sh.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const usage = `storecheck scan <domain-dir>...               in a backend: one JSON line for each folder, and the faults
storecheck read <host:port> <scan-file>       every folder by IMAP against a scan; the password is on stdin
storecheck compare <scan-file> <scan-file>    two backends against each other`

// folder is what one backend answers about one folder.
type folder struct {
	User    string   `json:"user"`
	Name    string   `json:"folder"`
	Format  string   `json:"format"`
	Valid   uint32   `json:"uid_validity"`
	Next    uint32   `json:"next_uid"`
	Records []record `json:"records"`
}

type record struct {
	UID      uint32   `json:"uid"`
	Filename string   `json:"filename"`
	Flags    []string `json:"flags"`
	Keywords []string `json:"keywords"`
	VSize    uint32   `json:"vsize"`
	GUID     string   `json:"guid"`
}

func main() {
	faults, err := run(os.Args[1:], os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "storecheck:", err)
		os.Exit(2)
	}
	if faults > 0 {
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out io.Writer) (int, error) {
	switch {
	case len(args) >= 2 && args[0] == "scan":
		return scan(args[1:], yarctl, out)
	case len(args) == 3 && args[0] == "read":
		folders, err := load(args[2])
		if err != nil {
			return 0, err
		}
		pass, err := bufio.NewReader(in).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		return readAll(args[1], strings.TrimRight(pass, "\r\n"), folders, out)
	case len(args) == 3 && args[0] == "compare":
		a, err := load(args[1])
		if err != nil {
			return 0, err
		}
		b, err := load(args[2])
		if err != nil {
			return 0, err
		}
		return report(out, compare(a, b), fmt.Sprintf("compared %d folders, %d records", len(a), records(a)))
	}
	return 0, errors.New(usage)
}

func report(out io.Writer, faults []string, sum string) (int, error) {
	for _, f := range faults {
		if _, err := fmt.Fprintln(out, "FAULT", f); err != nil {
			return 0, err
		}
	}
	_, err := fmt.Fprintf(out, "%s, %d faults\n", sum, len(faults))
	return len(faults), err
}

func records(fs []folder) int {
	n := 0
	for _, f := range fs {
		n += len(f.Records)
	}
	return n
}

func yarctl(args ...string) ([]byte, error) {
	b, err := exec.CommandContext(context.Background(), "yarctl", append([]string{"backend"}, args...)...).Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return nil, fmt.Errorf("yarctl %s: %s", strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
	}
	return b, err
}

// scan writes what the admin API of this pod answers, and the faults between
// that and the files of each account.
func scan(dirs []string, api func(...string) ([]byte, error), out io.Writer) (int, error) {
	var homes []string
	for _, d := range dirs {
		h, err := filepath.Glob(filepath.Join(d, "*@"+filepath.Base(d)))
		if err != nil {
			return 0, err
		}
		if len(h) == 0 {
			return 0, fmt.Errorf("no account in %s", d)
		}
		homes = append(homes, h...)
	}
	var (
		mu  sync.Mutex
		all []folder
		bad []string
		// trashed is no fault: a deleted folder whose file is still open (#3152).
		trashed int
		queue   = make(chan string)
		wg      sync.WaitGroup
	)
	for range 4 {
		wg.Go(func() {
			for home := range queue {
				fs, faults, held := scanUser(home, api)
				mu.Lock()
				all, bad, trashed = append(all, fs...), append(bad, faults...), trashed+held
				mu.Unlock()
			}
		})
	}
	for _, h := range homes {
		queue <- h
	}
	close(queue)
	wg.Wait()
	slices.SortFunc(all, func(a, b folder) int { return strings.Compare(a.key(), b.key()) })
	slices.Sort(bad)
	enc := json.NewEncoder(out)
	for _, f := range all {
		if err := enc.Encode(f); err != nil {
			return 0, err
		}
	}
	return report(out, bad, fmt.Sprintf("scanned %d accounts, %d folders, %d records, %d deleted folders in the trash", len(homes), len(all), records(all), trashed))
}

func (f folder) key() string { return f.User + " " + f.Name }

func scanUser(home string, api func(...string) ([]byte, error)) ([]folder, []string, int) {
	user := filepath.Base(home)
	format := ""
	for dir, name := range map[string]string{"Maildir": "maildir", "mdbox": "mdbox", "sdbox": "sdbox"} {
		if _, err := os.Stat(filepath.Join(home, dir)); err == nil {
			format = name
		}
	}
	// A folder that is listed but not made yet has no index to read.
	var list struct {
		Folders    []string
		NotCreated []string `json:"not_created"`
	}
	b, err := api("folder", "list", user)
	if err == nil {
		err = json.Unmarshal(b, &list)
	}
	if err != nil {
		return nil, []string{user + ": " + err.Error()}, 0
	}
	var fs []folder
	var bad []string
	for _, name := range list.Folders {
		if slices.Contains(list.NotCreated, name) {
			continue
		}
		f := folder{}
		b, err := api("index", "dump", user, name)
		if err == nil {
			err = json.Unmarshal(b, &f)
		}
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s %s: %v", user, name, err))
			continue
		}
		f.User, f.Name, f.Format = user, name, format
		fs = append(fs, f)
	}
	files, left, trashed, err := mailFiles(home, format)
	if err != nil {
		bad = append(bad, user+": "+err.Error())
	}
	gone, err := deletedFolders(home, format, list.Folders)
	if err != nil {
		bad = append(bad, user+": "+err.Error())
	}
	for _, g := range gone {
		bad = append(bad, user+": "+g)
	}
	for _, l := range left {
		bad = append(bad, user+": left on the disk: "+l)
	}
	return fs, append(bad, againstFiles(user, format, fs, files)...), trashed
}

// mailFiles lists the message files of a home as the index names them, and
// the .nfs files. mdbox keeps many messages in a file: only the read checks it.
func mailFiles(home, format string) (files, left []string, trashed int, err error) {
	err = filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == mailbox.TrashDir {
			entries, err := os.ReadDir(p)
			trashed += len(entries)
			return cmp.Or(err, fs.SkipDir)
		}
		if strings.HasPrefix(d.Name(), ".nfs") {
			left = append(left, strings.TrimPrefix(p, home+"/"))
			return nil
		}
		if d.IsDir() {
			return nil
		}
		switch dir := filepath.Base(filepath.Dir(p)); {
		case format == "maildir" && (dir == "cur" || dir == "new") && !strings.HasPrefix(d.Name(), "."):
			files = append(files, base(d.Name()))
		case format == "sdbox" && dir == "dbox-Mails" && strings.HasPrefix(d.Name(), "u."):
			rel := strings.TrimPrefix(filepath.Dir(filepath.Dir(p)), home+"/sdbox/mailboxes/")
			files = append(files, rel+"/"+strings.TrimPrefix(d.Name(), "u."))
		}
		return nil
	})
	return files, left, trashed, err
}

// deletedFolders names what a folder leaves behind: its line in the folder
// record, and with dbox its index directory.
func deletedFolders(home, format string, listed []string) ([]string, error) {
	var bad []string
	recorded, store, index := map[string]bool{}, map[string]bool{}, map[string]bool{}
	err := filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == mailbox.TrashDir {
			return fs.SkipDir
		}
		if d.Name() == "yarilo.folders" {
			return readRecord(p, recorded)
		}
		if d.IsDir() && d.Name() == "dbox-Mails" {
			rel := strings.TrimPrefix(filepath.Dir(p), home+"/")
			if name, ok := strings.CutPrefix(rel, format+"/mailboxes/"); ok {
				store[name] = true
			} else if _, name, ok := strings.Cut("/"+rel, "/index/mailboxes/"); ok {
				index[name] = true
			}
		}
		return nil
	})
	for name := range recorded {
		if !slices.Contains(listed, name) {
			bad = append(bad, "folder "+name+" is in yarilo.folders, not in the folder list")
		}
	}
	for name := range index {
		if !store[name] {
			bad = append(bad, "folder "+name+" has an index directory and none in the store")
		}
	}
	return bad, err
}

// readRecord replays a folder record: "+ <validity> <created> <name>" adds a
// folder, "- <name>" takes it away.
func readRecord(path string, into map[string]bool) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSuffix(line, "\n")
		if name, ok := strings.CutPrefix(line, "- "); ok {
			delete(into, name)
		} else if f := strings.SplitN(line, " ", 4); len(f) == 4 && f[0] == "+" {
			into[f[3]] = true
		}
	}
	return nil
}

func base(name string) string {
	b, _, _ := strings.Cut(name, ":2,")
	return b
}

func againstFiles(user, format string, fs []folder, files []string) []string {
	if format != "maildir" && format != "sdbox" {
		return nil
	}
	onDisk := map[string]int{}
	for _, f := range files {
		onDisk[f]++
	}
	var bad []string
	for _, f := range fs {
		for _, r := range f.Records {
			name := base(r.Filename)
			if format == "sdbox" {
				name = fmt.Sprintf("%s/%d", f.Name, r.UID)
			}
			if onDisk[name] == 0 {
				bad = append(bad, fmt.Sprintf("%s %s uid %d: in the index, no file %s", user, f.Name, r.UID, name))
				continue
			}
			onDisk[name]--
		}
	}
	for name, n := range onDisk {
		if n > 0 {
			bad = append(bad, fmt.Sprintf("%s: file %s is in no folder's index", user, name))
		}
	}
	return bad
}

// load reads the folders of a scan; its other lines are for a reader.
func load(path string) ([]folder, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var fs []folder
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && line[0] == '{' {
			var v folder
			if jerr := json.Unmarshal(line, &v); jerr != nil {
				return nil, fmt.Errorf("%s: %w", path, jerr)
			}
			fs = append(fs, v)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if len(fs) == 0 {
		return nil, fmt.Errorf("%s holds no folder", path)
	}
	return fs, nil
}

func compare(a, b []folder) []string {
	other := map[string]folder{}
	for _, f := range b {
		other[f.key()] = f
	}
	var bad []string
	for _, f := range a {
		g, ok := other[f.key()]
		if !ok {
			bad = append(bad, f.key()+": only the first backend has it")
			continue
		}
		delete(other, f.key())
		if f.Valid != g.Valid || f.Next != g.Next || len(f.Records) != len(g.Records) {
			bad = append(bad, fmt.Sprintf("%s: uidvalidity %d and %d, next uid %d and %d, records %d and %d", f.key(), f.Valid, g.Valid, f.Next, g.Next, len(f.Records), len(g.Records)))
			continue
		}
		for i, r := range f.Records {
			if x, y := r.text(), g.Records[i].text(); x != y {
				bad = append(bad, fmt.Sprintf("%s: %s and %s", f.key(), x, y))
			}
		}
	}
	for k := range other {
		bad = append(bad, k+": only the second backend has it")
	}
	slices.Sort(bad)
	return bad
}

func (r record) text() string {
	fl := append(slices.Clone(r.Flags), r.Keywords...)
	slices.Sort(fl)
	return fmt.Sprintf("uid %d %v size %d guid %s", r.UID, fl, r.VSize, r.GUID)
}
