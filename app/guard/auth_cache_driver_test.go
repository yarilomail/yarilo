package guard_test

import (
	"strings"
	"testing"
)

// Several yarilo-auth replicas with a per-process cache, or with tokens in
// one process, do not render: a token issued by one replica would not be
// found by another, and a memory cache answers differently on each and is
// flushed on one (#2789). The redis driver renders, with its digest key from
// the generated Secret, and the pod's config loads.
func TestAuthReplicasNeedRedisTokensAndCache(t *testing.T) {
	const redisTokens = `
components:
  auth:
    replicas: 2
    token:
      backend: redis
      redis_addr: "redis://r:6379/0"
`
	for _, tc := range []struct {
		name, values, refusal string
	}{
		{"memory tokens", "components:\n  auth:\n    replicas: 2\n", "requires components.auth.token.backend: redis"},
		{"memory cache", redisTokens, "requires components.auth.cache.driver: redis"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := renderWith(t, tc.values)
			if err == nil || !strings.Contains(string(out), tc.refusal) {
				t.Errorf("rendered, or refused for another reason: %v\n%s", err, lastLines(out))
			}
		})
	}

	t.Run("cache off", func(t *testing.T) {
		if out, err := renderWith(t, redisTokens+"    cache:\n      cache_size: \"0\"\n"); err != nil {
			t.Errorf("replicas with the cache off refused: %v\n%s", err, lastLines(out))
		}
	})

	t.Run("redis cache", func(t *testing.T) {
		out, err := renderWith(t, redisTokens+"    cache:\n      driver: redis\n")
		if err != nil {
			t.Fatalf("refused: %v\n%s", err, lastLines(out))
		}
		s := string(out)
		for _, want := range []string{"auth-cache-key", "AUTH_CACHE_DIGEST_KEY", `digest_key: "${AUTH_CACHE_DIGEST_KEY}"`, `driver: "redis"`} {
			if !strings.Contains(s, want) {
				t.Errorf("render lacks %s", want)
			}
		}
	})
}

func lastLines(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	return strings.Join(lines, "\n")
}
