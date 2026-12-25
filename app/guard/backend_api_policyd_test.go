package guard_test

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type policydEnv struct {
	url, tokenSecret string
	hasURL, hasToken bool
}

// policydEnvByContainer reads YARILO_POLICYD_URL and YARILO_POLICYD_TOKEN of
// every container of the Deployments and StatefulSets of a render.
func policydEnvByContainer(t *testing.T, out []byte) map[string][]policydEnv {
	t.Helper()
	got := map[string][]policydEnv{}
	for _, doc := range strings.Split(string(out), "\n---") {
		var obj struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name string `yaml:"name"`
							Env  []struct {
								Name      string `yaml:"name"`
								Value     string `yaml:"value"`
								ValueFrom struct {
									SecretKeyRef struct {
										Name     string `yaml:"name"`
										Key      string `yaml:"key"`
										Optional bool   `yaml:"optional"`
									} `yaml:"secretKeyRef"`
								} `yaml:"valueFrom"`
							} `yaml:"env"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("decode a rendered document: %v", err)
		}
		if obj.Kind != "Deployment" && obj.Kind != "StatefulSet" {
			continue
		}
		for _, c := range obj.Spec.Template.Spec.Containers {
			var e policydEnv
			for _, v := range c.Env {
				switch v.Name {
				case "YARILO_POLICYD_URL":
					e.hasURL, e.url = true, v.Value
				case "YARILO_POLICYD_TOKEN":
					ref := v.ValueFrom.SecretKeyRef
					if ref.Key != "token" || !ref.Optional {
						t.Errorf("%s: YARILO_POLICYD_TOKEN from %+v, want key token, optional", c.Name, ref)
					}
					e.hasToken, e.tokenSecret = true, ref.Name
				}
			}
			got[c.Name] = append(got[c.Name], e)
		}
	}
	return got
}

// The two policyd values of components.backendAPI reach the backend-api
// containers, the ones with the admin certificate, and no other container.
func TestThePolicydValuesReachTheBackendAPIContainers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		want policydEnv
	}{
		{"defaults", nil, policydEnv{}},
		{"stand values", []string{"-f", "../../helm_values/values-sandbox.yaml"},
			policydEnv{url: "https://policyd.yarilo-relay.svc:12342", tokenSecret: "policyd-admin-token", hasURL: true, hasToken: true}},
		{"the URL only", []string{"--set", "components.backendAPI.policyd.url=https://p:12342"},
			policydEnv{url: "https://p:12342", hasURL: true}},
		{"the Secret only", []string{"--set", "components.backendAPI.policyd.tokenSecret=s"},
			policydEnv{tokenSecret: "s", hasToken: true}},
		// Without the admin role the other containers carry the backend admin env too.
		{"internal TLS off", []string{"--set", "internalTLS.enabled=false",
			"--set", "components.backendAPI.policyd.url=https://p:12342",
			"--set", "components.backendAPI.policyd.tokenSecret=s"},
			policydEnv{url: "https://p:12342", tokenSecret: "s", hasURL: true, hasToken: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := helmOutput(t, append([]string{"template", "t", "../../helm"}, tc.args...)...)
			if err != nil {
				t.Fatalf("helm template: %v", err)
			}
			got := policydEnvByContainer(t, out)
			if len(got["yarilo-backend-api"]) == 0 {
				t.Fatal("no yarilo-backend-api container rendered; the row looks at nothing")
			}
			for name, envs := range got {
				for _, e := range envs {
					want := policydEnv{}
					if name == "yarilo-backend-api" {
						want = tc.want
					}
					if e != want {
						t.Errorf("%s: %+v, want %+v", name, e, want)
					}
				}
			}
		})
	}
}
