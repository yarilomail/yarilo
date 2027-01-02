package guard_test

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// mailShape is what a render does with the mail store: the claims it makes,
// the workloads that have the volume, and those with a container mounting it.
type mailShape struct{ claims, holders, mounters []string }

func mailShapeOf(t *testing.T, out []byte, volume string) mailShape {
	t.Helper()
	var s mailShape
	dec := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var obj struct {
			Kind     string
			Metadata struct{ Name string }
			Spec     struct {
				Template struct {
					Spec struct {
						Volumes    []struct{ Name string }
						Containers []struct {
							VolumeMounts []struct {
								Name string `yaml:"name"`
							} `yaml:"volumeMounts"`
						}
					}
				}
			}
		}
		err := dec.Decode(&obj)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimPrefix(obj.Metadata.Name, "yarilo-")
		if obj.Kind == "PersistentVolumeClaim" {
			s.claims = append(s.claims, name)
		}
		pod := obj.Spec.Template.Spec
		for _, v := range pod.Volumes {
			if v.Name == volume {
				s.holders = append(s.holders, name)
			}
		}
		mounted := false
		for _, c := range pod.Containers {
			for _, m := range c.VolumeMounts {
				mounted = mounted || m.Name == volume
			}
		}
		if mounted {
			s.mounters = append(s.mounters, name)
		}
	}
	slices.Sort(s.holders)
	slices.Sort(s.mounters)
	return s
}

func TestNoClaimIsMadeWithoutPersistence(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "storage:\n  persistence:\n    enabled: false\n")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	got := mailShapeOf(t, out, "mail")
	if slices.Contains(got.claims, "mail") || got.holders != nil || got.mounters != nil {
		t.Errorf("persistence is off and the render has %+v", got)
	}
}

// The stand's NFS overlay adds a second mail volume and leaves the first one.
func TestTheStandWithNFS(t *testing.T) {
	t.Parallel()
	out, err := helmCombined(t, "template", "yarilo", "../../helm", "-n", "yarilo-sb",
		"-f", "../../helm_values/values-sandbox.yaml", "-f", "../../helm_values/values-sandbox-nfs.yaml")
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	own, nfs := mailShapeOf(t, out, "mail"), mailShapeOf(t, out, "mail-nfs")
	for _, w := range own.mounters {
		if !slices.Contains(nfs.mounters, w) {
			t.Errorf("%s opens mail and has no NFS volume", w)
		}
	}
	if len(own.mounters) == 0 || !slices.Contains(own.claims, "mail") {
		t.Errorf("the ext4 claim: %+v", own)
	}
	if !strings.Contains(string(out), "mountPath: /var/mail/nfs\n") {
		t.Error("the volume is not at /var/mail/nfs")
	}
	if got := loadRendered(t, out).FTS.StorageType; got != "nfs" {
		t.Errorf("fts_storage_type %q", got)
	}
}
