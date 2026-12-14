package v1

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/utils/ptr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

// initVersionTestCluster returns a cluster with the given spec init image tag, whose running pods use the
// given init image tags. An empty running tag leaves that pod's init image unset.
func initVersionTestCluster(specInitTag string, runningInitTags ...string) *asdbv1.AerospikeCluster {
	cluster := &asdbv1.AerospikeCluster{}
	cluster.Spec.RackConfig.Racks = []asdbv1.Rack{{ID: 1}}
	cluster.Spec.PodSpec.AerospikeInitContainerSpec = &asdbv1.AerospikeInitContainerSpec{
		ImageNameAndTag: "aerospike-kubernetes-init:" + specInitTag,
	}

	if len(runningInitTags) > 0 {
		cluster.Status.Pods = make(map[string]asdbv1.AerospikePodStatus, len(runningInitTags))
	}

	for idx, tag := range runningInitTags {
		var image string
		if tag != "" {
			image = "aerospike/aerospike-kubernetes-init:" + tag
		}

		cluster.Status.Pods[fmt.Sprintf("pod-%d", idx)] = asdbv1.AerospikePodStatus{InitImage: image}
	}

	return cluster
}

func enableDynamicConfigUpdate(cluster *asdbv1.AerospikeCluster) {
	cluster.Spec.EnableDynamicConfigUpdate = ptr.To(true)
}

func enableNetworkLoadBalancer(cluster *asdbv1.AerospikeCluster) {
	cluster.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
	cluster.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress = "nlb.example.com"
}

func enableAdvertiseIPv6(cluster *asdbv1.AerospikeCluster) {
	cluster.Spec.RackConfig.Racks[0].AerospikeConfig.Value = map[string]any{
		asdbv1.ConfKeyService: map[string]any{
			asdbv1.ConfKeyAdvertiseIPv6: true,
		},
	}
}

func TestValidateInitVersionGatedFeatures(t *testing.T) {
	tests := []struct {
		enable      func(*asdbv1.AerospikeCluster)
		name        string
		specVersion string
		running     []string
		wantErr     []string // substrings; empty means no error
	}{
		{
			name:        "no gated feature ignores an old init",
			specVersion: "1.0.0",
			running:     []string{"1.0.0"},
		},
		{
			name:        "untagged init image rejected without a gated feature",
			specVersion: "latest",
			wantErr:     []string{"image version is mandatory"},
		},
		{
			name:        "no gated feature skips running pods",
			specVersion: "2.6.0",
			running:     []string{"latest"},
		},
		{
			name:        "dynamic config with old spec init",
			enable:      enableDynamicConfigUpdate,
			specVersion: "2.1.0",
			wantErr: []string{
				"cannot use enableDynamicConfigUpdate flag, init container version 2.1.0 is less than 2.2.0",
				"Please visit https://aerospike.com/docs/",
			},
		},
		{
			name:        "dynamic config with an old running pod",
			enable:      enableDynamicConfigUpdate,
			specVersion: "2.6.0",
			running:     []string{"2.6.0", "2.1.0"},
			wantErr:     []string{"some pods are running init container version 2.1.0, which is less than 2.2.0"},
		},
		{
			name:        "dynamic config with a running pod missing its init image",
			enable:      enableDynamicConfigUpdate,
			specVersion: "2.6.0",
			running:     []string{""},
			wantErr:     []string{"some pods are running init container version 1.0.0"},
		},
		{
			name:        "dynamic config supported",
			enable:      enableDynamicConfigUpdate,
			specVersion: "2.2.0",
			running:     []string{"2.2.0"},
		},
		{
			name:        "networkLoadBalancer with old spec init",
			enable:      enableNetworkLoadBalancer,
			specVersion: "2.5.5",
			wantErr: []string{
				"cannot use 'networkLoadBalancer' network type, init container version 2.5.5 is less than 2.6.0",
			},
		},
		{
			name:        "networkLoadBalancer with an old running pod",
			enable:      enableNetworkLoadBalancer,
			specVersion: "2.6.0",
			running:     []string{"2.5.5"},
			wantErr:     []string{"'networkLoadBalancer' network type, some pods are running init container version 2.5.5"},
		},
		{
			name:        "networkLoadBalancer supported by a dev init",
			enable:      enableNetworkLoadBalancer,
			specVersion: "2.6.0-dev1",
			running:     []string{"2.6.0-dev1"},
		},
		{
			name:        "advertise-ipv6 with old spec init",
			enable:      enableAdvertiseIPv6,
			specVersion: "2.5.4",
			wantErr:     []string{"cannot use advertise-ipv6, init container version 2.5.4 is less than 2.6.0"},
		},
		{
			name:        "advertise-ipv6 with an old running pod",
			enable:      enableAdvertiseIPv6,
			specVersion: "2.6.0",
			running:     []string{"2.6.0", "2.5.4"},
			wantErr:     []string{"advertise-ipv6, some pods are running init container version 2.5.4"},
		},
		{
			name:        "advertise-ipv6 supported",
			enable:      enableAdvertiseIPv6,
			specVersion: "2.6.0",
			running:     []string{"2.6.0"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster := initVersionTestCluster(tc.specVersion, tc.running...)
			if tc.enable != nil {
				tc.enable(cluster)
			}

			err := validateInitVersionGatedFeatures(cluster)

			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}

			if err == nil {
				t.Fatalf("expected an error containing %q", tc.wantErr)
			}

			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}
