package guard_test

import (
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type sharedLBService struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name        string            `yaml:"name"`
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"metadata"`
	Spec struct {
		Type                  string            `yaml:"type"`
		ExternalTrafficPolicy string            `yaml:"externalTrafficPolicy"`
		Selector              map[string]string `yaml:"selector"`
		ExternalIPs           []string          `yaml:"externalIPs"`
		LoadBalancerClass     string            `yaml:"loadBalancerClass"`
	} `yaml:"spec"`
}

// MetalLB gives one address to several Services only when all of them are
// Cluster or all select the same pods; any other Service in the group stays
// pending (acc1751). A Service that takes an address through externalIPs must
// be out of MetalLB, and one Service in the render must hold that address in
// MetalLB, or nothing answers ARP for it.
func TestSharedLoadBalancerAddressesCanBeShared(t *testing.T) {
	t.Parallel()
	const sandbox = "../../helm_values/values-sandbox.yaml"
	sets := [][]string{{sandbox}}
	overlays, err := filepath.Glob("../../helm_values/values-sandbox-*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range overlays {
		sets = append(sets, []string{sandbox, o})
	}
	examples, err := filepath.Glob("../../helm_values/examples/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range examples {
		sets = append(sets, []string{e})
	}
	// Rendered ahead and concurrently: the rows below run one after another.
	prefetch := make([][]string, 0, len(sets))
	for _, set := range sets {
		prefetch = append(prefetch, renderArgs(set))
	}
	helmPrefetch(prefetch...)
	shared := 0
	for _, set := range sets {
		t.Run(filepath.Base(set[len(set)-1]), func(t *testing.T) {
			out, err := helmOutput(t, renderArgs(set)...)
			if err != nil {
				t.Fatalf("helm template: %v", err)
			}
			groups := map[string][]sharedLBService{}
			held := map[string]bool{}
			var takers []sharedLBService
			dec := yaml.NewDecoder(strings.NewReader(string(out)))
			for {
				var s sharedLBService
				if err := dec.Decode(&s); err != nil {
					break
				}
				if s.Kind != "Service" || s.Spec.Type != "LoadBalancer" {
					continue
				}
				for _, k := range []string{"metallb.universe.tf/loadBalancerIPs", "metallb.io/loadBalancerIPs"} {
					for _, ip := range strings.Split(s.Metadata.Annotations[k], ",") {
						if ip = strings.TrimSpace(ip); ip != "" {
							held[ip] = true
						}
					}
				}
				if len(s.Spec.ExternalIPs) > 0 {
					takers = append(takers, s)
				}
				for _, k := range []string{"metallb.universe.tf/allow-shared-ip", "metallb.io/allow-shared-ip"} {
					if key := s.Metadata.Annotations[k]; key != "" {
						groups[key] = append(groups[key], s)
					}
				}
			}
			for key, svcs := range groups {
				if len(svcs) < 2 {
					continue
				}
				shared++
				allCluster, sameSelector := true, true
				var names []string
				for _, s := range svcs {
					names = append(names, s.Metadata.Name+"="+s.Spec.ExternalTrafficPolicy)
					allCluster = allCluster && s.Spec.ExternalTrafficPolicy == "Cluster"
					sameSelector = sameSelector && reflect.DeepEqual(s.Spec.Selector, svcs[0].Spec.Selector)
				}
				if !allCluster && !sameSelector {
					sort.Strings(names)
					t.Errorf("address %q is shared by Services with different pods that are not all Cluster: %v", key, names)
				}
			}
			for _, s := range takers {
				shared++
				if s.Spec.LoadBalancerClass == "" {
					t.Errorf("%s takes %v through externalIPs but stays in MetalLB: set loadBalancerClass", s.Metadata.Name, s.Spec.ExternalIPs)
				}
				for _, ip := range s.Spec.ExternalIPs {
					if !held[ip] {
						t.Errorf("%s takes %s through externalIPs, and no Service holds it in MetalLB", s.Metadata.Name, ip)
					}
				}
			}
		})
	}
	if shared == 0 {
		t.Fatal("no values file shares an address, in MetalLB or through externalIPs: the row would pass by reading nothing")
	}
}
