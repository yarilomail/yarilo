package guard_test

import (
	"path"
	"strings"
	"testing"
)

// yarctl's admin TLS settings name files the same container mounts: six
// backend containers once named the admin certificate that only backend-api
// mounts, and every yarctl command in them failed (#2806).
func TestAdminTLSEnvNamesAMountedCertificate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"sandbox", []string{"-f", "../../helm_values/values-sandbox.yaml"}},
		{"default", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checked := 0
			for _, d := range renderDocs(t, tc.args...) {
				if d.Kind != "Deployment" && d.Kind != "StatefulSet" {
					continue
				}
				for _, c := range d.Spec.Template.Spec.Containers {
					mounted := map[string]bool{}
					for _, m := range c.VolumeMounts {
						mounted[strings.TrimSuffix(m.MountPath, "/")] = true
					}
					for _, e := range c.Env {
						if !strings.HasPrefix(e.Name, "YARILO_ADMIN_TLS_") || e.Name == "YARILO_ADMIN_TLS_SERVER_NAME" {
							continue
						}
						checked++
						if !mounted[path.Dir(e.Value)] {
							t.Errorf("%s/%s: %s=%s, but %s is not mounted there", d.Metadata.Name, c.Name, e.Name, e.Value, path.Dir(e.Value))
						}
					}
				}
			}
			if tc.name == "sandbox" && checked == 0 {
				t.Fatal("no container sets YARILO_ADMIN_TLS_*; the guard looks at nothing")
			}
		})
	}
}
