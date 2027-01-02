package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// session is the little IMAP a read needs: one command at a time, literals in
// the answers.
type session struct {
	r *bufio.Reader
	w io.Writer
	n int
}

var literal = regexp.MustCompile(`\{(\d+)\}$`)

// answer is one untagged response: its text without the literals, and how many
// bytes those had.
type answer struct {
	text  string
	bytes []int
}

func (s *session) read() (answer, error) {
	var a answer
	for {
		l, err := s.r.ReadString('\n')
		if err != nil {
			return a, err
		}
		l = strings.TrimRight(l, "\r\n")
		m := literal.FindStringSubmatch(l)
		if m == nil {
			a.text += l
			return a, nil
		}
		a.text += strings.TrimSuffix(l, m[0])
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return a, err
		}
		got, err := io.CopyN(io.Discard, s.r, int64(n))
		if err != nil {
			return a, fmt.Errorf("literal of %d bytes ended after %d: %w", n, got, err)
		}
		a.bytes = append(a.bytes, n)
	}
}

func (s *session) do(cmd string) ([]answer, error) {
	s.n++
	tag := fmt.Sprintf("a%d ", s.n)
	if _, err := io.WriteString(s.w, tag+cmd+"\r\n"); err != nil {
		return nil, err
	}
	var out []answer
	for {
		a, err := s.read()
		if err != nil {
			return out, err
		}
		if rest, ok := strings.CutPrefix(a.text, tag); ok {
			if !strings.HasPrefix(rest, "OK") {
				return out, fmt.Errorf("answered %s", rest)
			}
			return out, nil
		}
		out = append(out, a)
	}
}

func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// userRead is how long one account may take to be read whole.
const userRead = 5 * time.Minute

func readAll(addr, pass string, folders []folder, out io.Writer) (int, error) {
	users := map[string][]folder{}
	var names []string
	for _, f := range folders {
		if users[f.User] == nil {
			names = append(names, f.User)
		}
		users[f.User] = append(users[f.User], f)
	}
	var (
		mu    sync.Mutex
		bad   []string
		queue = make(chan string)
		wg    sync.WaitGroup
	)
	for range 4 {
		wg.Go(func() {
			for u := range queue {
				var faults []string
				conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(context.Background(), "tcp", addr)
				if err == nil {
					err = conn.SetDeadline(time.Now().Add(userRead))
				}
				if err != nil {
					faults = []string{u + ": " + err.Error()}
				} else {
					faults = readUser(conn, u, pass, users[u])
				}
				if conn != nil {
					_ = conn.Close()
				}
				mu.Lock()
				bad = append(bad, faults...)
				mu.Unlock()
			}
		})
	}
	for _, u := range names {
		queue <- u
	}
	close(queue)
	wg.Wait()
	slices.Sort(bad)
	return report(out, bad, fmt.Sprintf("read %d accounts, %d folders, %d records", len(names), len(folders), records(folders)))
}

func readUser(conn io.ReadWriter, user, pass string, folders []folder) []string {
	s := &session{r: bufio.NewReader(conn), w: conn}
	if _, err := s.read(); err != nil {
		return []string{user + ": no greeting: " + err.Error()}
	}
	if _, err := s.do("LOGIN " + quote(user) + " " + quote(pass)); err != nil {
		return []string{user + ": login: " + err.Error()}
	}
	var bad []string
	for _, f := range folders {
		if strings.IndexFunc(f.Name, func(r rune) bool { return r > 126 || r == '&' }) >= 0 {
			bad = append(bad, f.key()+": not read, the name needs an encoding this tool has not")
			continue
		}
		if _, err := s.do("EXAMINE " + quote(f.Name)); err != nil {
			bad = append(bad, f.key()+": examine: "+err.Error())
			continue
		}
		var got []answer
		if len(f.Records) > 0 {
			var err error
			if got, err = s.do("UID FETCH 1:* (UID RFC822.SIZE BODY.PEEK[])"); err != nil {
				bad = append(bad, f.key()+": fetch: "+err.Error())
			}
		}
		bad = append(bad, againstRead(f, got)...)
	}
	_, _ = s.do("LOGOUT")
	return bad
}

var (
	fetched = regexp.MustCompile(`^\* \d+ FETCH `)
	uidOf   = regexp.MustCompile(`\bUID (\d+)`)
	sizeOf  = regexp.MustCompile(`\bRFC822\.SIZE (\d+)`)
)

func againstRead(f folder, got []answer) []string {
	want := map[string]uint32{}
	for _, r := range f.Records {
		want[strconv.FormatUint(uint64(r.UID), 10)] = r.VSize
	}
	var bad []string
	for _, a := range got {
		if !fetched.MatchString(a.text) {
			continue
		}
		u, z := uidOf.FindStringSubmatch(a.text), sizeOf.FindStringSubmatch(a.text)
		if u == nil || z == nil {
			bad = append(bad, f.key()+": an answer without UID or size: "+a.text)
			continue
		}
		size, known := want[u[1]]
		delete(want, u[1])
		switch {
		case !known:
			bad = append(bad, f.key()+" uid "+u[1]+": read, not in the index")
		case len(a.bytes) != 1:
			bad = append(bad, f.key()+" uid "+u[1]+": no body")
		case strconv.Itoa(a.bytes[0]) != z[1] || strconv.FormatUint(uint64(size), 10) != z[1]:
			bad = append(bad, fmt.Sprintf("%s uid %s: %d bytes read, RFC822.SIZE %s, the index says %d", f.key(), u[1], a.bytes[0], z[1], size))
		}
	}
	for u := range want {
		bad = append(bad, f.key()+" uid "+u+": in the index, not read")
	}
	return bad
}
