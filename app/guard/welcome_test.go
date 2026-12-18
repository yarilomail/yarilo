package guard_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// workloadMounts is where every container of every Deployment and StatefulSet
// mounts vol, keyed "<workload>/<container>", and whether any pod has it.
func workloadMounts(t *testing.T, out []byte, vol string) (map[string]string, bool) {
	t.Helper()
	mounts, volume := map[string]string{}, false
	for _, doc := range strings.Split(string(out), "\n---\n") {
		var obj struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name         string `yaml:"name"`
							VolumeMounts []struct {
								Name      string `yaml:"name"`
								MountPath string `yaml:"mountPath"`
								ReadOnly  bool   `yaml:"readOnly"`
							} `yaml:"volumeMounts"`
						} `yaml:"containers"`
						Volumes []struct {
							Name string `yaml:"name"`
						} `yaml:"volumes"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("parse chart output: %v", err)
		}
		if obj.Kind != "Deployment" && obj.Kind != "StatefulSet" {
			continue
		}
		for _, v := range obj.Spec.Template.Spec.Volumes {
			volume = volume || v.Name == vol
		}
		for _, c := range obj.Spec.Template.Spec.Containers {
			for _, m := range c.VolumeMounts {
				if m.Name == vol {
					if !m.ReadOnly {
						t.Errorf("%s mounts %s writable", c.Name, vol)
					}
					mounts[obj.Metadata.Name+"/"+c.Name] = m.MountPath
				}
			}
		}
	}
	return mounts, volume
}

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
      old.example: null
`

// The welcome texts are a ConfigMap mounted read-only in the backend API
// container alone, in either layout, and the configuration points at them.
func TestWelcomeTextsReachTheBackendAPIAlone(t *testing.T) {
	t.Parallel()
	for _, layout := range []string{"", "  backend: {coLocated: false}\n"} {
		out, err := renderWith(t, strings.Replace(welcomeValues, "components:\n", "components:\n"+layout, 1))
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, out)
		}
		keys, _, _ := scriptsShape(t, out, "welcome")
		if !slices.Equal(keys, []string{"default.eml", "example.org.eml"}) {
			t.Errorf("layout %q: ConfigMap keys %v, want default.eml and example.org.eml, the null entry dropped", layout, keys)
		}
		mounts, volume := workloadMounts(t, out, "welcome-messages")
		var got []string
		for c, p := range mounts {
			got = append(got, c[strings.IndexByte(c, '/')+1:])
			if p != "/etc/yarilo/welcome" {
				t.Errorf("layout %q: %s mounts it at %s", layout, c, p)
			}
		}
		if !slices.Equal(got, []string{"yarilo-backend-api"}) || !volume {
			t.Errorf("layout %q: mounted in %v (volume %v), want yarilo-backend-api alone", layout, got, volume)
		}
		if f := loadRendered(t, out).Welcome.MessageFile; f != "/etc/yarilo/welcome/%d.eml" {
			t.Errorf("layout %q: welcome_message_file %q", layout, f)
		}
	}
}

// No texts render no ConfigMap, volume or mount, and the welcome off.
func TestNoWelcomeTextsRenderNothing(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	keys, _, _ := scriptsShape(t, out, "welcome")
	mounts, volume := workloadMounts(t, out, "welcome")
	mounts2, volume2 := workloadMounts(t, out, "welcome-messages")
	if keys != nil || len(mounts)+len(mounts2) != 0 || volume || volume2 {
		t.Errorf("with no texts: keys %v, mounts %v %v, volume %v %v", keys, mounts, mounts2, volume, volume2)
	}
	if f := loadRendered(t, out).Welcome.MessageFile; f != "" {
		t.Errorf("welcome_message_file %q, want off", f)
	}
}

// An operator volume is mounted by its name at the same path, in the backend
// API container alone, and the chart adds no ConfigMap.
func TestWelcomeFromAnOperatorVolume(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "extraVolumes:\n- name: wm\n  emptyDir: {}\ncomponents:\n  welcome:\n    existingVolume: wm\n")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	keys, _, _ := scriptsShape(t, out, "welcome")
	mounts, _ := workloadMounts(t, out, "wm")
	var welcomeMounts []string
	for c, p := range mounts {
		if p == "/etc/yarilo/welcome" {
			welcomeMounts = append(welcomeMounts, c[strings.IndexByte(c, '/')+1:])
		}
	}
	if keys != nil || !slices.Equal(welcomeMounts, []string{"yarilo-backend-api"}) {
		t.Errorf("ConfigMap keys %v, welcome mounts %v; want none and the backend API alone", keys, welcomeMounts)
	}
}

func TestWelcomeChartRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, values, want string }{
		{"no default", "components:\n  welcome:\n    messages:\n      example.org: x\n", `"default" entry is required`},
		{"null default", "components:\n  welcome:\n    messages:\n      default: null\n      example.org: x\n", `"default" entry is required`},
		{"both sources", "components:\n  welcome:\n    messages:\n      default: x\n    existingVolume: wm\n", "not both"},
		{"with the extension", "components:\n  welcome:\n    messages:\n      default: x\n      example.org.eml: y\n", "without .eml"},
		{"bad name", "components:\n  welcome:\n    messages:\n      default: x\n      a/b: y\n", "is not default or a domain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := renderWith(t, tc.values)
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Errorf("err %v; output does not say %q", err, tc.want)
			}
		})
	}
}

// Only the backend API reads the texts: no other program imports the package
// that opens them, or the API that serves them, so every other process starts
// with welcome_message_file pointing at a path it does not have.
func TestOnlyTheBackendAPIOpensTheWelcomeTexts(t *testing.T) {
	t.Parallel()
	for pkg, allowed := range map[string][]string{
		`"github.com/yarilomail/yarilo/v2/internal/welcome"`:    {"app/yarilo-backend-api", "internal/backendapi"},
		`"github.com/yarilomail/yarilo/v2/internal/backendapi"`: {"app/yarilo-backend-api"},
	} {
		var importers []string
		for _, root := range []string{"../../app", "../../internal", "../../pkg", "../../cmd"} {
			_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
					return nil
				}
				b, err := os.ReadFile(p)
				if err == nil && strings.Contains(string(b), pkg) {
					dir := strings.TrimPrefix(filepath.Dir(p), "../../")
					if !slices.Contains(importers, dir) {
						importers = append(importers, dir)
					}
				}
				return nil
			})
		}
		slices.Sort(importers)
		if !slices.Equal(importers, allowed) {
			t.Errorf("%s imported by %v, want %v", pkg, importers, allowed)
		}
	}
}
