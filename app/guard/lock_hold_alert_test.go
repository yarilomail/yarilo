package guard_test

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// With the ServiceMonitor on, the chart renders the alert on a lock held past
// five minutes, naming the pod and the lock's class and saying what each
// reading asks for (#2835); with it off, nothing that needs the operator's CRD.
func TestTheLockHoldAlertIsRendered(t *testing.T) {
	t.Parallel()
	out, err := helmOutput(t, "template", "yarilo", "../../helm", "-f", "../../helm_values/values-sandbox.yaml",
		"--set", "telemetry.serviceMonitor.enabled=true")
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	type rule struct {
		Alert       string            `yaml:"alert"`
		Expr        string            `yaml:"expr"`
		Annotations map[string]string `yaml:"annotations"`
	}
	var found *rule
	for _, d := range strings.Split(string(out), "\n---") {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Groups []struct {
					Rules []rule `yaml:"rules"`
				} `yaml:"groups"`
			} `yaml:"spec"`
		}
		if yaml.Unmarshal([]byte(d), &doc) != nil || doc.Kind != "PrometheusRule" {
			continue
		}
		for _, g := range doc.Spec.Groups {
			for i := range g.Rules {
				if g.Rules[i].Alert == "YariloLockHeldTooLong" {
					found = &g.Rules[i]
				}
			}
		}
	}
	if found == nil {
		t.Fatal("no YariloLockHeldTooLong rule rendered")
	}
	if found.Expr != "max by (namespace, pod, class) (yarilo_locks_client_hold_oldest_seconds) > 300" {
		t.Errorf("expr %q", found.Expr)
	}
	// Both readings and what to do in each: a long job in the pod's log is
	// left to finish; with none, the writer is hung and the pod restarted.
	for _, want := range []string{"{{ $labels.pod }}", "{{ $labels.class }}", "an index rebuild", "a full scan for search",
		"a re-encryption", "this pod's log, let it finish", "with no such job in the log, a writer is hung: restart the pod"} {
		if !strings.Contains(found.Annotations["description"], want) {
			t.Errorf("description %q does not carry %q", found.Annotations["description"], want)
		}
	}

	off, err := helmOutput(t, "template", "yarilo", "../../helm", "-f", "../../helm_values/values-sandbox.yaml",
		"--set", "telemetry.serviceMonitor.enabled=false")
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	if strings.Contains(string(off), "kind: PrometheusRule") {
		t.Error("a PrometheusRule rendered without the ServiceMonitor")
	}
}
