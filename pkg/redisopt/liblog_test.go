package redisopt

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }

// lines parses the buffer: every line must be one JSON object with time,
// level and msg.
func (s *syncBuf) lines(t *testing.T) []map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(s.b.Bytes()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("a line is not one JSON object: %q: %v", sc.Text(), err)
		}
		for _, k := range []string{"time", "level", "msg"} {
			if _, ok := m[k]; !ok {
				t.Fatalf("line without %s: %q", k, sc.Text())
			}
		}
		out = append(out, m)
	}
	return out
}

// jsonDefault points slog.Default at a JSON handler on a buffer for the test.
func jsonDefault(t *testing.T, level slog.Level) *syncBuf {
	t.Helper()
	b := &syncBuf{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(b, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return b
}

// A new master is INFO, the other library lines Debug, and at info only the
// master line is written.
func TestTheLevelsOfTheLibraryLines(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level slog.Level
		want  []string
	}{
		{"debug", slog.LevelDebug, []string{
			`INFO redis client: sentinel: new master="mymaster" addr="10.0.0.5:6379"`,
			`DEBUG redis client: sentinel: discovered new sentinel="10.0.0.6:26379" for master="mymaster"`,
			`DEBUG redis client: sentinel: GetMasterAddrByName name="mymaster" failed: refused`,
		}},
		{"info", slog.LevelInfo, []string{`INFO redis client: sentinel: new master="mymaster" addr="10.0.0.5:6379"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := jsonDefault(t, tc.level)
			l := libLog{}
			l.Printf(context.Background(), "sentinel: new master=%q addr=%q", "mymaster", "10.0.0.5:6379")
			l.Printf(context.Background(), "sentinel: discovered new sentinel=%q for master=%q", "10.0.0.6:26379", "mymaster")
			l.Printf(nil, "sentinel: GetMasterAddrByName name=%q failed: %s", "mymaster", "refused") //nolint:staticcheck // the library may pass no context
			var got []string
			for _, m := range b.lines(t) {
				got = append(got, m["level"].(string)+" "+m["msg"].(string))
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// A real line of the library reaches the JSON handler once Client has run: a
// Sentinel that does not know SENTINEL makes the client log its failed query.
func TestClientSendsTheLibraryLogToSlog(t *testing.T) {
	b := jsonDefault(t, slog.LevelDebug)
	mr := miniredis.RunT(t)
	opt := &redis.Options{DialTimeout: time.Second, MaxRetries: -1}
	c := Client(opt, Sentinel{Addrs: []string{mr.Addr()}, Master: "mymaster"})
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_ = c.Ping(ctx).Err()
	for _, l := range b.lines(t) {
		if msg, _ := l["msg"].(string); strings.HasPrefix(msg, "redis client: sentinel: ") && l["level"] == "DEBUG" {
			return
		}
	}
	t.Fatalf("no Debug line of the library in the slog handler:\n%s", b.b.String())
}
