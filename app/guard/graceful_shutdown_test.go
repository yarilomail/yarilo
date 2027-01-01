package guard_test

import (
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type shutdownDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				TerminationGracePeriodSeconds *int `yaml:"terminationGracePeriodSeconds"`
				Containers                    []struct {
					Name      string `yaml:"name"`
					Lifecycle struct {
						PreStop struct {
							Exec struct {
								Command []string `yaml:"command"`
							} `yaml:"exec"`
						} `yaml:"preStop"`
					} `yaml:"lifecycle"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

func renderShutdownWorkloads(t *testing.T, args ...string) []shutdownDoc {
	t.Helper()
	out, err := helmOutput(t, append([]string{"template", "yarilo", "../../helm", "-f", "../../helm_values/values-sandbox.yaml"}, args...)...)
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	var docs []shutdownDoc
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var d shutdownDoc
		if err := dec.Decode(&d); err != nil {
			break
		}
		if d.Kind == "StatefulSet" || d.Kind == "Deployment" {
			docs = append(docs, d)
		}
	}
	return docs
}

// yarilo-fts waits the protocol containers' preStop sleep, so it gets SIGTERM
// with them and not 5 s before (#3093). The sleep and the grace period render
// as set, an explicit 0 as well, with no default of the chart in between.
func TestTheGracefulShutdownValuesReachEveryContainer(t *testing.T) {
	t.Parallel()
	for _, r := range []struct{ sleep, grace string }{{"7", "52"}, {"0", "0"}} {
		t.Run("sleep "+r.sleep+" grace "+r.grace, func(t *testing.T) {
			t.Parallel()
			docs := renderShutdownWorkloads(t, "--set", "gracefulShutdown.preStopSleepSeconds="+r.sleep,
				"--set", "gracefulShutdown.terminationGracePeriodSeconds="+r.grace)
			want := "sleep " + r.sleep
			backend, logins := 0, 0
			for _, d := range docs {
				spec := d.Spec.Template.Spec
				if strings.HasSuffix(d.Metadata.Name, "-login") || d.Kind == "StatefulSet" && strings.Contains(d.Metadata.Name, "backend") {
					got := "unset"
					if spec.TerminationGracePeriodSeconds != nil {
						got = strconv.Itoa(*spec.TerminationGracePeriodSeconds)
					}
					if got != r.grace {
						t.Errorf("%s %s: terminationGracePeriodSeconds %s, want %s", d.Kind, d.Metadata.Name, got, r.grace)
					}
					if strings.HasSuffix(d.Metadata.Name, "-login") {
						logins++
					}
				}
				if d.Kind != "StatefulSet" || !strings.Contains(d.Metadata.Name, "backend") {
					continue
				}
				backend++
				for _, c := range spec.Containers {
					cmd := strings.Join(c.Lifecycle.PreStop.Exec.Command, " ")
					if c.Name == "yarilo-fts" || c.Name == "yarilo-imap" {
						if !strings.HasSuffix(cmd, want) {
							t.Errorf("%s: preStop %q, want one ending %q", c.Name, cmd, want)
						}
					}
				}
			}
			if backend == 0 || logins == 0 {
				t.Fatalf("rendered %d backend StatefulSets and %d login Deployments; the row checks nothing", backend, logins)
			}
		})
	}
}
