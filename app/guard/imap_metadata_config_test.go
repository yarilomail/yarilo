package guard_test

import (
	"slices"
	"strings"
	"testing"
)

// The chart's defaults load as every client with METADATA; a list of networks
// and imap_metadata false reach the loaded config as written, and a list with
// imap_metadata false renders a configuration the pod refuses.
func TestIMAPMetadataValuesReachTheConfig(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	if got := loadRendered(t, out).Protocol.IMAP; !got.IMAPMetadata || len(got.IMAPMetadataNetworks) != 0 {
		t.Fatalf("defaults: imap_metadata %v, imap_metadata_networks %v", got.IMAPMetadata, got.IMAPMetadataNetworks)
	}

	out, err = renderWith(t, `
protocol:
  imap:
    imap_metadata_networks: [10.42.0.0/16, 192.0.2.7, "2001:db8::/32"]
`)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	want := []string{"10.42.0.0/16", "192.0.2.7", "2001:db8::/32"}
	if got := loadRendered(t, out).Protocol.IMAP; !got.IMAPMetadata || !slices.Equal(got.IMAPMetadataNetworks, want) {
		t.Fatalf("networks: imap_metadata %v, imap_metadata_networks %v, want %v", got.IMAPMetadata, got.IMAPMetadataNetworks, want)
	}

	out, err = renderWith(t, `
protocol:
  imap:
    imap_metadata: false
`)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	if got := loadRendered(t, out).Protocol.IMAP; got.IMAPMetadata {
		t.Fatal("imap_metadata false loaded as true")
	}

	out, err = renderWith(t, `
protocol:
  imap:
    imap_metadata: false
    imap_metadata_networks: [10.42.0.0/16]
`)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	if err := loadRenderedErr(t, out); err == nil || !strings.Contains(err.Error(), "imap_metadata is false") {
		t.Fatalf("a list with imap_metadata false loaded: %v", err)
	}
}
