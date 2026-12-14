package quota

import "testing"

// quota_storage_grace is a size or a whole percentage from 1 to 100; anything
// else is an error, where a size that did not parse used to be 0.
func TestParseGrace(t *testing.T) {
	for _, r := range []struct {
		in      string
		bytes   int64
		percent int
		bad     bool
	}{
		{"10M", 10 << 20, 0, false},
		{"0", 0, 0, false},
		{"100", 100, 0, false},
		{"+5K", 5 << 10, 0, false},
		{"10%", 0, 10, false},
		{"1%", 0, 1, false},
		{"100%", 0, 100, false},
		{"0%", 0, 0, true},
		{"101%", 0, 0, true},
		{"150%", 0, 0, true},
		{"2.5%", 0, 0, true},
		{"-5%", 0, 0, true},
		{"+5%", 0, 0, true},
		{"%", 0, 0, true},
		{"10%M", 0, 0, true},
		{"10X", 0, 0, true},
		{"M", 0, 0, true},
		{"", 0, 0, true},
	} {
		b, p, err := ParseGrace(r.in)
		if (err != nil) != r.bad || b != r.bytes || p != r.percent {
			t.Errorf("ParseGrace(%q) = %d, %d, %v; want %d, %d, bad %v", r.in, b, p, err, r.bytes, r.percent, r.bad)
		}
	}
}

// On a 1000-byte limit, 10 % lets a delivery bring the usage to 1100 bytes and
// not to 1101, as a 100-byte size does; with no limit there is no grace.
func TestTheGraceBoundary(t *testing.T) {
	lim := Limits{StorageBytes: 1000}
	for _, p := range []struct {
		name   string
		policy Policy
	}{
		{"10%", Policy{StorageGracePercent: 10, StorageGrace: 10 << 20}},
		{"100 bytes", Policy{StorageGrace: 100}},
	} {
		g := p.policy.GraceFor(lim.StorageBytes)
		if IsOverWithGrace(Usage{StorageBytes: 900}, lim, 200, 1, g) {
			t.Errorf("%s: a delivery to exactly 1100 bytes was refused", p.name)
		}
		if !IsOverWithGrace(Usage{StorageBytes: 900}, lim, 201, 1, g) {
			t.Errorf("%s: a delivery to 1101 bytes was taken", p.name)
		}
	}
	if g := (Policy{StorageGracePercent: 10}).GraceFor(0); g != 0 {
		t.Errorf("no limit gave a grace of %d bytes, want 0", g)
	}
}
