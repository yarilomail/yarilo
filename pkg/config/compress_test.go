package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// protocol.imap.compress_deflate is on and compress_memory_guard auto by
// default; the guard takes auto or disabled and refuses anything else
// (#2883).
func TestCompressKeysAreLoaded(t *testing.T) {
	d := Defaults()
	if !d.Protocol.IMAP.CompressDeflate || d.Protocol.IMAP.CompressMemoryGuard != CompressMemoryGuardAuto {
		t.Fatalf("defaults: compress_deflate %v, compress_memory_guard %q", d.Protocol.IMAP.CompressDeflate, d.Protocol.IMAP.CompressMemoryGuard)
	}
	for _, tc := range []struct {
		yaml, want string // want "" accepts
		deflate    bool
		guard      string
	}{
		{"compress_deflate: false", "", false, "auto"},
		{"compress_memory_guard: disabled", "", true, "disabled"},
		{"compress_memory_guard: auto", "", true, "auto"},
		{"compress_memory_guard: off", `"off" is neither "auto" nor "disabled"`, false, ""},
		{`compress_memory_guard: ""`, `"" is neither`, false, ""},
	} {
		p := filepath.Join(t.TempDir(), "y.yaml")
		if err := os.WriteFile(p, []byte("protocol:\n  imap:\n    "+tc.yaml+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(p)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.yaml, err)
		case tc.want == "" && (cfg.Protocol.IMAP.CompressDeflate != tc.deflate || cfg.Protocol.IMAP.CompressMemoryGuard != tc.guard):
			t.Errorf("%s: loaded %v / %q", tc.yaml, cfg.Protocol.IMAP.CompressDeflate, cfg.Protocol.IMAP.CompressMemoryGuard)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want a refusal saying %q", tc.yaml, err, tc.want)
		}
	}
}
