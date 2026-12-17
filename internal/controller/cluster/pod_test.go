/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cluster

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/aerospike/aerospike-management-lib/asconfig"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/configschema"
)

// ptrUint32 returns a pointer to v.
func ptrUint32(v uint32) *uint32 { return &v }

// makePod creates a minimal Pod with the given name for use in restart-type maps.
func makePod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}
}

// ---------------------------------------------------------------------------
// mfdDelayForRestart
// ---------------------------------------------------------------------------

func TestMFDDelayForRestart(t *testing.T) {
	trueVal := true
	localStorageClass := "local-ssd"

	tests := []struct {
		delay                       *uint32
		restartTypeMap              map[string]RestartType
		name                        string
		pods                        []*corev1.Pod
		deleteLocalStorageOnRestart *bool
		localStorageClasses         []string
		localStorageVolumes         []asdbv1.VolumeSpec
		// configMFD sets aerospikeConfig.service.migrate-fill-delay for the test rack.
		// 0 (default) means the key is absent from the config, which GetMigrateFillDelay also returns as 0.
		configMFD uint32
		// wantDelay: value returned as the pre-quiesce MFD target.
		//   - override value when OverrideMigrateFillDelay > 0 and a pod restart is needed
		//   - configMFD in all other cases (including warm-only batches, which now return
		//     configMFD so waitForMultipleNodesSafeStopReady can correct any stale elevated MFD)
		wantDelay uint32
		// wantDrain: true = MFD was transiently raised (override / DeleteLocalStorageOnRestart);
		//            zero it before the stability check. false = set to migrateFillDelay directly.
		wantDrain bool
	}{
		{
			name:           "nil RestartStrategy, no deleteLocalStorageOnRestart → configMFD (0), no drain",
			delay:          nil,
			pods:           []*corev1.Pod{makePod("pod-0")},
			restartTypeMap: map[string]RestartType{"pod-0": podRestart},
			wantDelay:      0,
			wantDrain:      false,
		},
		{
			name:           "zero OverrideMigrateFillDelay → configMFD (0), no drain",
			delay:          ptrUint32(0),
			pods:           []*corev1.Pod{makePod("pod-0")},
			restartTypeMap: map[string]RestartType{"pod-0": podRestart},
			wantDelay:      0,
			wantDrain:      false,
		},
		{
			name:           "nil restartTypeMap with OverrideMigrateFillDelay assumes pod restart",
			delay:          ptrUint32(120),
			pods:           []*corev1.Pod{makePod("pod-0")},
			restartTypeMap: nil,
			wantDelay:      120,
			wantDrain:      true,
		},
		{
			// Upgrade path: safelyDeletePodsAndEnsureImageUpdated passes (nil, nil) because
			// restartTypeMap==nil already signals "all pods are full restarts"; the pod list
			// is never inspected and must be safe to omit.
			name:           "upgrade path: nil pods + nil restartTypeMap → override, drain",
			delay:          ptrUint32(120),
			pods:           nil,
			restartTypeMap: nil,
			wantDelay:      120,
			wantDrain:      true,
		},
		{
			name:           "at least one pod has podRestart with OverrideMigrateFillDelay → override, drain",
			delay:          ptrUint32(120),
			pods:           []*corev1.Pod{makePod("pod-0")},
			restartTypeMap: map[string]RestartType{"pod-0": podRestart},
			wantDelay:      120,
			wantDrain:      true,
		},
		{
			name:  "all pods are warm (quickRestart) only → no pod restart needed",
			delay: ptrUint32(120),
			pods:  []*corev1.Pod{makePod("pod-0"), makePod("pod-1")},
			restartTypeMap: map[string]RestartType{
				"pod-0": quickRestart,
				"pod-1": quickRestart,
			},
			wantDelay: 0,
			wantDrain: false,
		},
		{
			// Regression: a warm-only batch that follows a podRestart batch (in a previous
			// reconcile) may find MFD still elevated at the override value. mfdDelayForRestart
			// must return configMFD (not 0) so that waitForMultipleNodesSafeStopReady corrects
			// MFD before the stability check, even when drainBeforeStability=false.
			name:      "warm-only batch with non-zero configMFD → returns configMFD, no drain",
			configMFD: 30,
			pods:      []*corev1.Pod{makePod("pod-0"), makePod("pod-1")},
			restartTypeMap: map[string]RestartType{
				"pod-0": quickRestart,
				"pod-1": quickRestart,
			},
			wantDelay: 30,
			wantDrain: false,
		},
		{
			name:  "mix: one quickRestart and one podRestart with OverrideMigrateFillDelay → override, drain",
			delay: ptrUint32(120),
			pods:  []*corev1.Pod{makePod("pod-0"), makePod("pod-1")},
			restartTypeMap: map[string]RestartType{
				"pod-0": quickRestart,
				"pod-1": podRestart,
			},
			wantDelay: 120,
			wantDrain: true,
		},
		{
			name:           "no pods to restart → no pod restart needed",
			delay:          ptrUint32(120),
			pods:           []*corev1.Pod{},
			restartTypeMap: map[string]RestartType{},
			wantDelay:      0,
			wantDrain:      false,
		},
		// DeleteLocalStorageOnRestart (original master behavior — aerospike.conf MFD not set → 0)
		{
			name:                        "deleteLocalStorageOnRestart + local storage volume → aerospike.conf delay (0), drain",
			delay:                       nil,
			deleteLocalStorageOnRestart: &trueVal,
			localStorageClasses:         []string{localStorageClass},
			localStorageVolumes: []asdbv1.VolumeSpec{
				{
					Name: "data",
					Source: asdbv1.VolumeSource{
						PersistentVolume: &asdbv1.PersistentVolumeSpec{StorageClass: localStorageClass},
					},
				},
			},
			pods:           []*corev1.Pod{makePod("pod-0")},
			restartTypeMap: map[string]RestartType{"pod-0": podRestart},
			wantDelay:      0,
			wantDrain:      true,
		},
		{
			name:                        "deleteLocalStorageOnRestart but no local storage volumes → configMFD (0), no drain",
			delay:                       nil,
			deleteLocalStorageOnRestart: &trueVal,
			localStorageClasses:         []string{localStorageClass},
			localStorageVolumes:         []asdbv1.VolumeSpec{},
			pods:                        []*corev1.Pod{makePod("pod-0")},
			restartTypeMap:              map[string]RestartType{"pod-0": podRestart},
			wantDelay:                   0,
			wantDrain:                   false,
		},
		{
			name: "deleteLocalStorageOnRestart + local storage + " +
				"only warm restart → no pod restart needed",
			delay:                       nil,
			deleteLocalStorageOnRestart: &trueVal,
			localStorageClasses:         []string{localStorageClass},
			localStorageVolumes: []asdbv1.VolumeSpec{
				{
					Name: "data",
					Source: asdbv1.VolumeSource{
						PersistentVolume: &asdbv1.PersistentVolumeSpec{StorageClass: localStorageClass},
					},
				},
			},
			pods:           []*corev1.Pod{makePod("pod-0")},
			restartTypeMap: map[string]RestartType{"pod-0": quickRestart},
			wantDelay:      0,
			wantDrain:      false,
		},
		{
			name: "OverrideMigrateFillDelay takes precedence when " +
				"deleteLocalStorageOnRestart is also set",
			delay:                       ptrUint32(120),
			deleteLocalStorageOnRestart: &trueVal,
			localStorageClasses:         []string{localStorageClass},
			localStorageVolumes: []asdbv1.VolumeSpec{
				{
					Name: "data",
					Source: asdbv1.VolumeSource{
						PersistentVolume: &asdbv1.PersistentVolumeSpec{StorageClass: localStorageClass},
					},
				},
			},
			pods:           []*corev1.Pod{makePod("pod-0")},
			restartTypeMap: map[string]RestartType{"pod-0": podRestart},
			wantDelay:      120,
			wantDrain:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestAerospikeCluster("test-ns", "test-cluster")
			if tc.delay != nil {
				cluster.Spec.RestartStrategy = &asdbv1.RestartStrategy{OverrideMigrateFillDelay: tc.delay}
			}

			if tc.configMFD != 0 {
				// Apply configMFD to both the cluster-level and rack-level AerospikeConfig so
				// GetMigrateFillDelay reads the correct value regardless of which is used.
				svcMap := cluster.Spec.RackConfig.Racks[0].AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
				svcMap[asdbv1.ConfKeyMigrateFillDelay] = int64(tc.configMFD)
			}

			rackState := newTestRackState(cluster)
			rackState.Rack.Storage.DeleteLocalStorageOnRestart = tc.deleteLocalStorageOnRestart
			rackState.Rack.Storage.LocalStorageClasses = tc.localStorageClasses
			rackState.Rack.Storage.Volumes = tc.localStorageVolumes

			r := newTestReconciler(t, cluster, &interceptor.Funcs{})
			gotDelay, gotDrain, err := r.mfdDelayForRestart(rackState, tc.pods, tc.restartTypeMap)
			require.NoError(t, err)
			require.Equal(t, tc.wantDelay, gotDelay, "delay mismatch")
			require.Equal(t, tc.wantDrain, gotDrain, "drainBeforeStability mismatch")
		})
	}
}

func TestGetServerFailedAndActivePods(t *testing.T) {
	serverFailedPod := runningPod("server-fail", serverCrashLoopContainer())
	serverFailedRecentPod := recentPod("server-fail-recent", serverCrashLoopContainer())
	healthyPod := runningPod("healthy",
		serverContainer(true),
		sidecarContainer("monitor", true, false),
	)
	sidecarNotReadyPod := runningPod("sidecar-fail",
		serverContainer(true),
		sidecarContainer("monitor", false, true),
	)

	tests := []struct {
		name            string
		pods            []*corev1.Pod
		wantFailed      []string
		wantGrace       []string
		wantActive      []string
		withGracePeriod bool
	}{
		{
			name:       "empty list returns all empty",
			pods:       []*corev1.Pod{},
			wantFailed: nil,
			wantGrace:  nil,
			wantActive: nil,
		},
		{
			name:       "healthy pod is active",
			pods:       []*corev1.Pod{healthyPod},
			wantActive: []string{"healthy"},
		},
		{
			name:       "server-failed pod (past grace) goes to failed",
			pods:       []*corev1.Pod{serverFailedPod},
			wantFailed: []string{"server-fail"},
		},
		{
			// Within grace period and withGracePeriod=true: should be in grace slice.
			name:            "server-failed pod within grace period goes to grace slice",
			pods:            []*corev1.Pod{serverFailedRecentPod},
			withGracePeriod: true,
			wantGrace:       []string{"server-fail-recent"},
		},
		{
			// withGracePeriod=false: grace is disabled, pod goes directly to failed.
			name:            "server-failed pod within grace period but grace disabled goes to failed",
			pods:            []*corev1.Pod{serverFailedRecentPod},
			withGracePeriod: false,
			wantFailed:      []string{"server-fail-recent"},
		},
		{
			// Sidecar-not-ready pod must always be classified as active regardless of
			// withGracePeriod, because CheckServerFailedWithGrace ignores sidecars.
			name:       "sidecar-not-ready pod is always active",
			pods:       []*corev1.Pod{sidecarNotReadyPod},
			wantActive: []string{"sidecar-fail"},
		},
		{
			name:       "mixed: server-failed, sidecar-not-ready and healthy",
			pods:       []*corev1.Pod{serverFailedPod, sidecarNotReadyPod, healthyPod},
			wantFailed: []string{"server-fail"},
			wantActive: []string{"sidecar-fail", "healthy"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failed, grace, active := getServerFailedAndActivePods(tt.pods, tt.withGracePeriod)

			assertPodNames(t, "failed", podNames(failed), tt.wantFailed)
			assertPodNames(t, "grace", podNames(grace), tt.wantGrace)
			assertPodNames(t, "active", podNames(active), tt.wantActive)
		})
	}
}

func TestGetSidecarNotReadyPods(t *testing.T) {
	now := metav1.Now()

	tests := []struct {
		name     string
		pods     []*corev1.Pod
		wantPods []string
	}{
		{
			name:     "empty list returns empty",
			pods:     []*corev1.Pod{},
			wantPods: nil,
		},
		{
			// Server ready, sidecar not ready: this is the definition of a sidecar-not-ready pod.
			name: "server ready and sidecar not ready is returned",
			pods: []*corev1.Pod{
				runningPod("sidecar-fail",
					serverContainer(true),
					sidecarContainer("monitor", false, true),
				),
			},
			wantPods: []string{"sidecar-fail"},
		},
		{
			// All containers ready: not a sidecar-failed pod.
			name: "fully ready pod is not returned",
			pods: []*corev1.Pod{
				runningPod("all-ready",
					serverContainer(true),
					sidecarContainer("monitor", true, false),
				),
			},
			wantPods: nil,
		},
		{
			// Server not ready: IsAerospikeServerReady returns false, so this is
			// a server-failed pod, not a sidecar-failed pod.
			name: "server not ready pod is not returned",
			pods: []*corev1.Pod{
				runningPod("server-fail",
					serverContainer(false),
				),
			},
			wantPods: nil,
		},
		{
			// Terminating pods must always be excluded.
			name: "terminating pod is not returned",
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "terminating",
						DeletionTimestamp: &now,
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							serverContainer(true),
							sidecarContainer("monitor", false, true),
						},
					},
				},
			},
			wantPods: nil,
		},
		{
			name: "only sidecar-failed pods are returned from a mixed list",
			pods: []*corev1.Pod{
				runningPod("sidecar-fail",
					serverContainer(true),
					sidecarContainer("monitor", false, true),
				),
				runningPod("all-ready",
					serverContainer(true),
					sidecarContainer("monitor", true, false),
				),
				runningPod("server-fail",
					serverContainer(false),
				),
			},
			wantPods: []string{"sidecar-fail"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getSidecarNotReadyPods(tt.pods)
			assertPodNames(t, "sidecar-not-ready", podNames(got), tt.wantPods)
		})
	}
}

// podNames extracts pod names from a slice for easier assertion output.
func podNames(pods []*corev1.Pod) []string {
	if len(pods) == 0 {
		return nil
	}

	names := make([]string, len(pods))
	for i, p := range pods {
		names[i] = p.Name
	}

	return names
}

// assertPodNames checks that got contains exactly the same names as want
// (order-independent).
func assertPodNames(t *testing.T, label string, got, want []string) {
	t.Helper()

	if len(got) != len(want) {
		t.Errorf("%s: got %v (len %d), want %v (len %d)", label, got, len(got), want, len(want))
		return
	}

	wantSet := sets.New(want...)

	for _, n := range got {
		if !wantSet.Has(n) {
			t.Errorf("%s: unexpected pod %q in result %v (wanted %v)", label, n, got, want)
		}
	}
}

// TestRunningAerospikeConfig pins that the rendered config a pod carries reads back in the
// CR's shape, so the api/v1 accessors work on it unchanged. The index-checkpoint keys are
// the ones that matter: the per-pod checkpoint decision is taken entirely from them.
func TestRunningAerospikeConfig(t *testing.T) {
	const renderedConf = `
service {
    index-checkpoint-path /mnt/index-ckpt
    proto-fd-max 15000
}

namespace ckpt {
    replication-factor 2
    storage-engine memory {
        data-size 4G
    }
}

namespace skipped {
    replication-factor 2
    skip-checkpoint true
    storage-engine memory {
        data-size 1G
    }
}

namespace dev {
    replication-factor 2
    storage-engine device {
        device /test/dev/xvdf
    }
}
`

	podWithConf := func(conf string) *corev1.Pod {
		pod := runningPod("pod-0", serverContainer(true))
		if conf != "" {
			pod.Annotations = map[string]string{asdbv1.AerospikeConfAnnotation: conf}
		}

		return pod
	}

	t.Run("rendered config reads back in the CR's shape", func(t *testing.T) {
		conf, err := runningAerospikeConfig(logr.Discard(), podWithConf(renderedConf))
		require.NoError(t, err)
		require.NotNil(t, conf)

		require.Equal(t, "/mnt/index-ckpt", asdbv1.GetIndexCheckpointPath(conf))
		// "skipped" opted out, "dev" has no volatile index to save.
		require.ElementsMatch(t, []string{"ckpt", "dev"}, asdbv1.GetIndexCheckpointNamespaces(conf))
		// 4G de-humanized by the conf reader, so it compares numerically against the CR.
		require.Equal(t,
			map[string]int{"ckpt": 4 * 1024 * 1024 * 1024, "skipped": 1024 * 1024 * 1024},
			asdbv1.GetInMemoryNsDataSizes(conf),
		)
	})

	t.Run("no annotation - no config, no error", func(t *testing.T) {
		conf, err := runningAerospikeConfig(logr.Discard(), podWithConf(""))
		require.NoError(t, err)
		require.Nil(t, conf)
	})

	t.Run("unparseable annotation - error", func(t *testing.T) {
		_, err := runningAerospikeConfig(logr.Discard(),
			podWithConf("namespace test {\n}\nnamespace test {\n}\n"))
		require.Error(t, err)
	})
}

// TestConfigDiffSchema covers the schema the config diff is computed with for a pod, from
// the cluster's validation policy and the operator setting.
func TestConfigDiffSchema(t *testing.T) {
	allowFallback := &asdbv1.ValidationPolicySpec{AllowConfigSchemaFallback: true}

	prev := configschema.SetResolver(configschema.NewResolver(configschema.SchemaMap{"8.2.0": "{}"}))

	t.Cleanup(func() { configschema.SetResolver(prev) })

	reconcilerWith := func(policy *asdbv1.ValidationPolicySpec) *SingleClusterReconciler {
		return &SingleClusterReconciler{
			Log: logr.Discard(),
			aeroCluster: &asdbv1.AerospikeCluster{
				Spec: asdbv1.AerospikeClusterSpec{ValidationPolicy: policy},
			},
		}
	}

	// podOn returns a pod running the given server version. conf, when set, is the config
	// last applied to the pod, which a diff is computed from.
	podOn := func(version, conf string) *corev1.Pod {
		pod := makePod("pod-0")
		pod.Spec.Containers = []corev1.Container{{
			Name:  asdbv1.AerospikeServerContainerName,
			Image: "aerospike/aerospike-server-enterprise:" + version,
		}}

		if conf != "" {
			pod.Annotations = map[string]string{asdbv1.AerospikeConfAnnotation: conf}
		}

		return pod
	}

	rackState := &RackState{Rack: &asdbv1.Rack{}}

	tests := []struct {
		policy *asdbv1.ValidationPolicySpec
		name   string
		// unvalidated is the operator's setting that lets a version run without a schema.
		unvalidated string
		version     string
		want        string
	}{
		{name: "own schema", version: "8.2.0.1", policy: allowFallback, want: "8.2.0.1"},
		{name: "fallback uses the lower schema", version: "8.2.5.0", policy: allowFallback, want: "8.2.0"},
		{name: "nothing relaxed keeps the version", version: "8.2.5.0", want: "8.2.5.0"},
		{name: "runs without a schema", version: "8.2.5.0", unvalidated: "true"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, tc.unvalidated)

			diff, schemaVersion, err := reconcilerWith(tc.policy).configDiff(rackState, podOn(tc.version, ""))
			require.NoError(t, err)
			require.Empty(t, diff)
			require.Equal(t, tc.want, schemaVersion)
		})
	}

	// A config that does not parse fails any attempt to compute a diff.
	const brokenConf = "namespace test {\n}\nnamespace test {\n}\n"

	t.Run("a version that runs without a schema computes no diff", func(t *testing.T) {
		t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "true")

		diff, schemaVersion, err := reconcilerWith(nil).configDiff(rackState, podOn("8.2.5.0", brokenConf))
		require.NoError(t, err)
		require.Empty(t, diff)
		require.Empty(t, schemaVersion)
	})

	t.Run("a fallback still computes the diff", func(t *testing.T) {
		_, _, err := reconcilerWith(allowFallback).configDiff(rackState, podOn("8.2.5.0", brokenConf))
		require.Error(t, err)
	})
}

// TestGetConfDiffSetDefaultTTLMinusOne pins that set default-ttl -1 (never expire) is
// applied dynamically as -1, and not as 0, which means "use the namespace default-ttl".
func TestGetConfDiffSetDefaultTTLMinusOne(t *testing.T) {
	schemaMap, err := configschema.NewSchemaMap()
	require.NoError(t, err)
	asconfig.InitFromMap(logr.Discard(), schemaMap)

	const key = "namespaces.{test}.sets.{s1}.default-ttl"

	// Numbers are float64, as json.Unmarshal decodes the CR's aerospikeConfig.
	spec := func(ttl float64) map[string]interface{} {
		return map[string]interface{}{
			"service": map[string]interface{}{"proto-fd-max": float64(15000)},
			"namespaces": []interface{}{
				map[string]interface{}{
					"name":               "test",
					"replication-factor": float64(2),
					"nsup-period":        float64(60),
					"storage-engine": map[string]interface{}{
						"type":      "memory",
						"data-size": float64(1073741824),
					},
					"sets": []interface{}{
						map[string]interface{}{"name": "s1", "default-ttl": ttl},
					},
				},
			},
		}
	}

	// The pod annotation holds the config text rendered from the spec the pod last applied.
	annotations := func(ttl float64) map[string]string {
		asConf, err := asconfig.NewMapAsConfig(logr.Discard(), spec(ttl))
		require.NoError(t, err)

		return map[string]string{asdbv1.AerospikeConfAnnotation: asConf.ToConfFile()}
	}

	testCases := []struct {
		want       interface{} // nil means no diff
		name       string
		specTTL    float64
		runningTTL float64
	}{
		{name: "-1 from 3600", specTTL: -1, runningTTL: 3600, want: int64(-1)},
		{name: "-1 from 0", specTTL: -1, runningTTL: 0, want: int64(-1)},
		{name: "3600 from -1", specTTL: 3600, runningTTL: -1, want: uint64(3600)},
		{name: "-1 unchanged", specTTL: -1, runningTTL: -1},
	}

	for _, version := range []string{"7.0.0.26", "8.2.1.0"} {
		for _, tc := range testCases {
			t.Run(version+" "+tc.name, func(t *testing.T) {
				diff, err := getConfDiff(logr.Discard(), spec(tc.specTTL), annotations(tc.runningTTL), version)
				require.NoError(t, err)

				if tc.want == nil {
					require.Empty(t, diff)
					return
				}

				require.Equal(t, tc.want, diff[key][asconfig.Update])
				require.True(t, isAllDynamicConfig(logr.Discard(), diff, version))
			})
		}
	}
}
