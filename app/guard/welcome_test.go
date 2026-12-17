package guard_test

import (
	"slices"
	"strings"
	"testing"
)

const welcomeValues = `components:
  pop3: {enabled: true}
  lmtp: {enabled: true}
  jmap: {enabled: true}
  submission: {enabled: true}
  welcome:
    messages:
      default: |
        Subject: Welcome

        Hello %u.
      example.org: |
        Subject: Welcome to example.org

        Hello %n.
`

// Welcome messages are a ConfigMap mounted read-only where a session opens a
// mailbox, imap, pop3, lmtp and jmap, and nowhere else; the pod loads a
// configuration that points at them.
func TestWelcomeMessagesReachEverySessionContainer(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, welcomeValues)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	keys, _, _ := scriptsShape(t, out, "welcome")
	if !slices.Equal(keys, []string{"default.eml", "example.org.eml"}) {
		t.Errorf("ConfigMap keys %v, want default.eml and example.org.eml", keys)
	}
	_, mounts, volume := scriptsShape(t, out, "welcome-messages")
	want := []string{"yarilo-imap", "yarilo-jmap", "yarilo-lmtp", "yarilo-pop3"}
	var got []string
	for c, p := range mounts {
		got = append(got, c)
		if p != "/etc/yarilo/welcome" {
			t.Errorf("%s mounts it at %s", c, p)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) || !volume {
		t.Errorf("mounted in %v (volume %v), want %v", got, volume, want)
	}
	cfg := loadRendered(t, out)
	if w := cfg.Welcome; w.MessageFile != "/etc/yarilo/welcome/%d.eml" || w.LockTTL != 30 || w.LockWait != 35 {
		t.Errorf("loaded welcome %+v", w)
	}
}

// No messages render no ConfigMap, volume or mount, and the welcome off.
func TestNoWelcomeMessagesRenderNothing(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	keys, mounts, volume := scriptsShape(t, out, "welcome")
	_, mounts2, volume2 := scriptsShape(t, out, "welcome-messages")
	if keys != nil || len(mounts)+len(mounts2) != 0 || volume || volume2 {
		t.Errorf("with no messages: keys %v, mounts %v %v, volume %v %v", keys, mounts, mounts2, volume, volume2)
	}
	if cfg := loadRendered(t, out); cfg.Welcome.MessageFile != "" {
		t.Errorf("welcome_message_file %q, want off", cfg.Welcome.MessageFile)
	}
}

// An operator volume is mounted by its name at the same path, the chart adds
// no ConfigMap, and the lock keys reach the configuration.
func TestWelcomeFromAnOperatorVolume(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "extraVolumes:\n- name: wm\n  emptyDir: {}\ncomponents:\n  pop3: {enabled: true}\n  lmtp: {enabled: true}\n  jmap: {enabled: true}\n  welcome:\n    existingVolume: wm\n    lock_ttl: 10\n    lock_wait: 12\n")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	keys, _, _ := scriptsShape(t, out, "welcome")
	_, mounts, _ := scriptsShape(t, out, "wm")
	if keys != nil || len(mounts) != 4 {
		t.Errorf("ConfigMap keys %v, mounts %v; want none and four", keys, mounts)
	}
	for c, p := range mounts {
		if p != "/etc/yarilo/welcome" {
			t.Errorf("%s mounts it at %s", c, p)
		}
	}
	cfg := loadRendered(t, out)
	if w := cfg.Welcome; w.MessageFile != "/etc/yarilo/welcome/%d.eml" || w.LockTTL != 10 || w.LockWait != 12 {
		t.Errorf("loaded welcome %+v", w)
	}
}

func TestWelcomeChartRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, values, want string }{
		{"no default", "components:\n  welcome:\n    messages:\n      example.org: x\n", `"default" entry is required`},
		{"both sources", "components:\n  welcome:\n    messages:\n      default: x\n    existingVolume: wm\n", "not both"},
		{"bad file name", "components:\n  welcome:\n    messages:\n      default: x\n      a/b: y\n", "cannot be a file name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := renderWith(t, tc.values)
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Errorf("err %v; output does not say %q", err, tc.want)
			}
		})
	}
}

// A text set to null is taken away, as null takes away any value in helm: the
// ConfigMap leaves it out, and with every text gone the welcome is off.
func TestANullWelcomeTextIsTakenAway(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "components:\n  welcome:\n    messages:\n      default: |\n        Subject: Welcome\n\n        Hello %u.\n      example.org: null\n")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	if keys, _, _ := scriptsShape(t, out, "welcome"); !slices.Equal(keys, []string{"default.eml"}) {
		t.Errorf("ConfigMap keys %v, want default.eml alone", keys)
	}
	out, err = renderWith(t, "components:\n  welcome:\n    messages:\n      default: null\n")
	if err != nil {
		t.Fatalf("helm template with every text null: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "welcome-messages") || loadRendered(t, out).Welcome.MessageFile != "" {
		t.Error("every text null still renders a welcome")
	}
}
