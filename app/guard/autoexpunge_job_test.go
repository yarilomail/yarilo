package guard_test

import (
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/yarilomail/yarilo/v2/pkg/mtls"
)

type cronDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Data map[string]string `yaml:"data"`
	Spec struct {
		Schedule                   string `yaml:"schedule"`
		TimeZone                   string `yaml:"timeZone"`
		ConcurrencyPolicy          string `yaml:"concurrencyPolicy"`
		StartingDeadlineSeconds    int    `yaml:"startingDeadlineSeconds"`
		SuccessfulJobsHistoryLimit int    `yaml:"successfulJobsHistoryLimit"`
		FailedJobsHistoryLimit     int    `yaml:"failedJobsHistoryLimit"`
		JobTemplate                struct {
			Spec struct {
				BackoffLimit          int  `yaml:"backoffLimit"`
				ActiveDeadlineSeconds *int `yaml:"activeDeadlineSeconds"`
				Template              struct {
					Spec struct {
						Containers []struct {
							Image   string   `yaml:"image"`
							Command []string `yaml:"command"`
							Env     []struct {
								Name      string         `yaml:"name"`
								Value     string         `yaml:"value"`
								ValueFrom map[string]any `yaml:"valueFrom"`
							} `yaml:"env"`
							VolumeMounts []struct {
								Name      string `yaml:"name"`
								MountPath string `yaml:"mountPath"`
							} `yaml:"volumeMounts"`
						} `yaml:"containers"`
						Volumes []struct {
							Name   string `yaml:"name"`
							Secret *struct {
								SecretName string `yaml:"secretName"`
							} `yaml:"secret"`
						} `yaml:"volumes"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		} `yaml:"jobTemplate"`
		Template struct {
			Spec struct {
				Containers []struct {
					Name  string `yaml:"name"`
					Image string `yaml:"image"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

func renderCron(t *testing.T, args ...string) []cronDoc {
	t.Helper()
	out, err := helmOutput(t, append([]string{"template", "yarilo", "../../helm", "-f", "../../helm_values/values-sandbox.yaml"}, args...)...)
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	var docs []cronDoc
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var d cronDoc
		if err := dec.Decode(&d); err != nil {
			break
		}
		docs = append(docs, d)
	}
	return docs
}

// No schedule, no CronJob. With one, the job runs the command for every user
// one run at a time, with the approved keys, the backend's image, the token
// from its Secret and a certificate of its own role.
func TestTheAutoexpungeJobIsRenderedOnlyWithASchedule(t *testing.T) {
	t.Parallel()
	for _, d := range renderCron(t) {
		if d.Kind == "CronJob" {
			t.Fatalf("a CronJob %s renders with no schedule", d.Metadata.Name)
		}
	}
	docs := renderCron(t, "--set", "components.backendAPI.autoexpungeJob.schedule=17 3 * * *",
		"--set", "components.backendAPI.autoexpungeJob.timeZone=Europe/Kyiv")
	var job *cronDoc
	secrets := map[string]cronDoc{}
	backendImage := ""
	for i, d := range docs {
		switch d.Kind {
		case "CronJob":
			job = &docs[i]
		case "Secret":
			secrets[d.Metadata.Name] = d
		case "StatefulSet":
			if len(d.Spec.Template.Spec.Containers) > 0 {
				backendImage = d.Spec.Template.Spec.Containers[0].Image
			}
		}
	}
	if job == nil {
		t.Fatal("no CronJob with a schedule")
	}
	s := job.Spec
	if s.Schedule != "17 3 * * *" || s.TimeZone != "Europe/Kyiv" || s.ConcurrencyPolicy != "Forbid" || s.StartingDeadlineSeconds != 600 ||
		s.SuccessfulJobsHistoryLimit != 1 || s.FailedJobsHistoryLimit != 3 || s.JobTemplate.Spec.BackoffLimit != 0 ||
		s.JobTemplate.Spec.ActiveDeadlineSeconds != nil {
		t.Errorf("the job's spec is %+v", s)
	}
	pod := s.JobTemplate.Spec.Template.Spec
	if len(pod.Containers) != 1 {
		t.Fatalf("%d containers", len(pod.Containers))
	}
	c := pod.Containers[0]
	if c.Image != backendImage || strings.Join(c.Command, " ") != "yarctl backend autoexpunge run --all" {
		t.Errorf("image %q (backend %q), command %v", c.Image, backendImage, c.Command)
	}
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
		if e.Name == "YARILO_BACKEND_API_TOKEN" || e.Name == "YARILO_ADMIN_TOKEN" {
			if e.Value != "" || e.ValueFrom["secretKeyRef"] == nil {
				t.Errorf("%s is not taken from a Secret", e.Name)
			}
		}
	}
	if !strings.HasPrefix(env["YARILO_BACKEND_API_URL"], "https://") || env["YARILO_ADMIN_URL"] == "" {
		t.Errorf("the job does not reach backend-api over TLS and the director: %v", env)
	}
	certDir := ""
	for _, m := range c.VolumeMounts {
		if m.MountPath == "/etc/yarilo/internal-tls" {
			certDir = m.MountPath
			for _, v := range pod.Volumes {
				if v.Name == m.Name && v.Secret != nil {
					sec, ok := secrets[v.Secret.SecretName]
					if !ok {
						t.Fatalf("the job mounts %s, which the chart does not make", v.Secret.SecretName)
					}
					if role, err := mtls.RoleOf(pemCert(t, sec.Data["tls.crt"])); err != nil || role != mtls.RoleAutoexpunge {
						t.Errorf("the job presents role %q (%v), want %q", role, err, mtls.RoleAutoexpunge)
					}
				}
			}
		}
	}
	if certDir == "" || env["YARILO_ADMIN_TLS_CERT"] != certDir+"/tls.crt" {
		t.Errorf("the client certificate %q is not the one mounted at %q", env["YARILO_ADMIN_TLS_CERT"], certDir)
	}
	if !slices.Contains(mtls.Allowed(mtls.ListenerBackendAPI), mtls.RoleAutoexpunge) ||
		!slices.Contains(mtls.Allowed(mtls.ListenerDirectorAPI), mtls.RoleAutoexpunge) ||
		slices.Contains(mtls.Allowed(mtls.ListenerLocks), mtls.RoleAutoexpunge) {
		t.Error("the job's role reaches more or less than the backend API and the director's")
	}
}
