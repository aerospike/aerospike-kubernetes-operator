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
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/internal/controller/common"
)

const podIPsEnvVar = "MY_POD_IPS"

func replicaCount(n int32) *int32 { return &n }

func podWithServerArgs(args []string) *corev1.Pod {
	return &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "sidecar"},
				{Name: asdbv1.AerospikeServerContainerName, Args: args},
			},
		},
	}
}

// TestWaitForSTSPodsServerReady covers the three fast-path branches of
// waitForSTSPodsServerReady that complete without any sleep:
//
//  1. The pod name is in ignorablePodNames → skip entirely, return nil.
//  2. The pod's server container is already ready → return nil on first poll.
//  3. The pod's server container is in CrashLoopBackOff → PodFailed, return error on first poll.
func TestWaitForSTSPodsServerReady(t *testing.T) {
	const stsName = clusterName + "-1"

	aeroCluster := newTestAerospikeCluster(namespace, clusterName)

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: stsName, Namespace: namespace},
		Spec:       appsv1.StatefulSetSpec{Replicas: replicaCount(1)},
		Status:     appsv1.StatefulSetStatus{Replicas: 1},
	}

	t.Run("ignorable pod is skipped without any k8s poll", func(t *testing.T) {
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{}, sts)

		// No pod is pre-created; if the function tried to Get it, fake client
		// would return NotFound → error.  The ignorable-skip path must prevent
		// that Get from ever being issued.
		podName := stsName + "-0"

		if err := r.waitForSTSPodsServerReady(context.Background(), sts, sets.New(podName)); err != nil {
			t.Errorf("expected nil for ignorable pod, got: %v", err)
		}
	})

	t.Run("pod with running server container succeeds on first poll", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: stsName + "-0", Namespace: namespace},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{serverContainer(true)},
			},
		}
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{}, sts, pod)

		if err := r.waitForSTSPodsServerReady(context.Background(), sts, sets.New[string]()); err != nil {
			t.Errorf("expected nil for running server container, got: %v", err)
		}
	})

	t.Run("server container in CrashLoopBackOff returns error on first poll", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: stsName + "-0", Namespace: namespace},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{serverCrashLoopContainer()},
			},
		}
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{}, sts, pod)

		if err := r.waitForSTSPodsServerReady(context.Background(), sts, sets.New[string]()); err == nil {
			t.Error("expected an error for CrashLoopBackOff server container, got nil")
		}
	})

	t.Run("multiple pods: second pod ignorable, first pod running — succeeds", func(t *testing.T) {
		multiSTS := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: stsName, Namespace: namespace},
			Spec:       appsv1.StatefulSetSpec{Replicas: replicaCount(2)},
			Status:     appsv1.StatefulSetStatus{Replicas: 2},
		}

		pod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: stsName + "-0", Namespace: namespace},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{serverContainer(true)},
			},
		}

		// pod-1 is ignorable; no pod object is pre-created for it so any Get
		// would return NotFound — the skip must fire before the Get.
		ignorable := sets.New(stsName + "-1")
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{}, multiSTS, pod0)

		if err := r.waitForSTSPodsServerReady(context.Background(), multiSTS, ignorable); err != nil {
			t.Errorf("expected nil when running pod + ignorable pod, got: %v", err)
		}
	})

	t.Run("pod stuck in ContainerCreating exhausts retries and returns ErrStatefulSetNotReady", func(t *testing.T) {
		// Override retry knobs so the test completes in < 1 ms.
		origMax, origInterval := podStatusMaxRetry, podStatusRetryInterval
		podStatusMaxRetry = 1
		podStatusRetryInterval = 0

		defer func() { podStatusMaxRetry, podStatusRetryInterval = origMax, origInterval }()

		// Pod exists but server container is not ready (ContainerCreating — no
		// State set, Ready=false). CheckServerFailedWithGrace returns PodHealthy
		// for this state, so the function retries until the limit and wraps
		// common.ErrStatefulSetNotReady.
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: stsName + "-0", Namespace: namespace},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: asdbv1.AerospikeServerContainerName, Ready: false},
				},
			},
		}
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{}, sts, pod)

		err := r.waitForSTSPodsServerReady(context.Background(), sts, sets.New[string]())
		if !errors.Is(err, common.ErrStatefulSetNotReady) {
			t.Errorf("expected common.ErrStatefulSetNotReady for stuck pod, got: %v", err)
		}
	})
}

// TestGetFinalVolumeAttachmentsForVolume validates the selective init-container
// auto-mount logic introduced to avoid mounting irrelevant volumes (ConfigMap,
// Secret, EmptyDir without an Aerospike path) in the aerospike-init container.
//
// Rules under test:
//   - PV volumes (block or filesystem) are always auto-mounted in the init container.
//   - Non-PV volumes with an Aerospike attachment are auto-mounted (the init container
//     needs them to set up the workdir).
//   - Non-PV volumes without an Aerospike attachment are NOT auto-mounted; the init
//     container has no code that touches them.
//   - Explicit volume.InitContainers entries are always honoured regardless of the
//     above rules.
func TestGetFinalVolumeAttachmentsForVolume(t *testing.T) {
	const workDir = "/opt/aerospike"

	// hasInitContainerAutoMount returns true when the returned initContainerAttachments
	// contains the automatic aerospike-init attachment (identified by ContainerName).
	hasInitContainerAutoMount := func(attachments []asdbv1.VolumeAttachment) bool {
		for _, a := range attachments {
			if a.ContainerName == asdbv1.AerospikeInitContainerName {
				return true
			}
		}

		return false
	}

	t.Run("PV block volume is auto-mounted in init container", func(t *testing.T) {
		vol := &asdbv1.VolumeSpec{
			Name: "block-vol",
			Source: asdbv1.VolumeSource{
				PersistentVolume: &asdbv1.PersistentVolumeSpec{
					VolumeMode: corev1.PersistentVolumeBlock,
				},
			},
		}

		initAttachments, _ := getFinalVolumeAttachmentsForVolume(vol, workDir)

		assert.True(t, hasInitContainerAutoMount(initAttachments),
			"PV block volume must be auto-mounted in the init container for wiping")
	})

	t.Run("PV filesystem volume is auto-mounted in init container", func(t *testing.T) {
		vol := &asdbv1.VolumeSpec{
			Name: "fs-vol",
			Source: asdbv1.VolumeSource{
				PersistentVolume: &asdbv1.PersistentVolumeSpec{
					VolumeMode: corev1.PersistentVolumeFilesystem,
				},
			},
		}

		initAttachments, _ := getFinalVolumeAttachmentsForVolume(vol, workDir)

		assert.True(t, hasInitContainerAutoMount(initAttachments),
			"PV filesystem volume must be auto-mounted in the init container for initialization")
	})

	t.Run("non-PV volume with Aerospike attachment is auto-mounted in init container", func(t *testing.T) {
		vol := &asdbv1.VolumeSpec{
			Name: "hostpath-workdir",
			Source: asdbv1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: "/mnt/data"},
			},
			Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
				Path: "/opt/aerospike/data",
			},
		}

		initAttachments, _ := getFinalVolumeAttachmentsForVolume(vol, workDir)

		assert.True(t, hasInitContainerAutoMount(initAttachments),
			"non-PV volume used by Aerospike must be auto-mounted so the init container can set up the workdir")
	})

	t.Run("ConfigMap volume without Aerospike attachment is NOT auto-mounted in init container", func(t *testing.T) {
		vol := &asdbv1.VolumeSpec{
			Name: "sidecar-config",
			Source: asdbv1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "my-config"},
				},
			},
		}

		initAttachments, _ := getFinalVolumeAttachmentsForVolume(vol, workDir)

		assert.False(t, hasInitContainerAutoMount(initAttachments),
			"ConfigMap volume not used by Aerospike must not be auto-mounted in the init container")
	})

	t.Run("Secret volume without Aerospike attachment is NOT auto-mounted in init container", func(t *testing.T) {
		vol := &asdbv1.VolumeSpec{
			Name: "sidecar-secret",
			Source: asdbv1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: "my-secret"},
			},
		}

		initAttachments, _ := getFinalVolumeAttachmentsForVolume(vol, workDir)

		assert.False(t, hasInitContainerAutoMount(initAttachments),
			"Secret volume not used by Aerospike must not be auto-mounted in the init container")
	})

	t.Run("EmptyDir volume without Aerospike attachment is NOT auto-mounted in init container", func(t *testing.T) {
		vol := &asdbv1.VolumeSpec{
			Name:   "scratch",
			Source: asdbv1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}

		initAttachments, _ := getFinalVolumeAttachmentsForVolume(vol, workDir)

		assert.False(t, hasInitContainerAutoMount(initAttachments),
			"EmptyDir volume not used by Aerospike must not be auto-mounted in the init container")
	})

	t.Run("explicit volume.InitContainers entries are always honoured", func(t *testing.T) {
		const customInitContainer = "my-custom-init"

		vol := &asdbv1.VolumeSpec{
			Name:   "sidecar-config",
			Source: asdbv1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}},
			InitContainers: []asdbv1.VolumeAttachment{
				{ContainerName: customInitContainer, Path: "/custom/path"},
			},
		}

		initAttachments, _ := getFinalVolumeAttachmentsForVolume(vol, workDir)

		// The aerospike-init auto-mount must be absent, but the explicit user entry must be present.
		assert.False(t, hasInitContainerAutoMount(initAttachments),
			"aerospike-init auto-mount must not appear for a non-PV, non-Aerospike volume")

		found := false

		for _, a := range initAttachments {
			if a.ContainerName == customInitContainer {
				found = true
				break
			}
		}

		assert.True(t, found, "explicit volume.InitContainers entry must always be included")
	})

	t.Run("auto-mount path uses volume name as path segment", func(t *testing.T) {
		const volName = "my-pv"

		vol := &asdbv1.VolumeSpec{
			Name: volName,
			Source: asdbv1.VolumeSource{
				PersistentVolume: &asdbv1.PersistentVolumeSpec{
					VolumeMode: corev1.PersistentVolumeFilesystem,
				},
			},
		}

		initAttachments, _ := getFinalVolumeAttachmentsForVolume(vol, workDir)

		for _, a := range initAttachments {
			if a.ContainerName == asdbv1.AerospikeInitContainerName {
				assert.Equal(t, "/"+volName, a.Path,
					"auto-mount path must be /<volumeName>")

				return
			}
		}

		t.Fatal("aerospike-init auto-mount attachment not found")
	})
}

func TestPreviewFeaturesArgs(t *testing.T) {
	testCases := []struct {
		name     string
		features []string
		want     []string
	}{
		{
			name:     "no features set",
			features: nil,
			want:     nil,
		},
		{
			name:     "single feature",
			features: []string{asdbv1.PreviewFeatureIndexCheckpoint},
			want:     []string{"--preview", asdbv1.PreviewFeatureIndexCheckpoint},
		},
		{
			name:     "multiple features are comma joined, sorted",
			features: []string{asdbv1.PreviewFeatureIndexCheckpoint, "another-feature"},
			want:     []string{"--preview", "another-feature," + asdbv1.PreviewFeatureIndexCheckpoint},
		},
		{
			name:     "declaration order does not change the args",
			features: []string{"another-feature", asdbv1.PreviewFeatureIndexCheckpoint},
			want:     []string{"--preview", "another-feature," + asdbv1.PreviewFeatureIndexCheckpoint},
		},
		{
			name:     "duplicates collapse",
			features: []string{asdbv1.PreviewFeatureIndexCheckpoint, asdbv1.PreviewFeatureIndexCheckpoint},
			want:     []string{"--preview", asdbv1.PreviewFeatureIndexCheckpoint},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, previewFeaturesArgs(tc.features))
		})
	}
}

// TestPreviewFeaturesTransitions pins the restart decision for the CR edits an operator
// actually makes. Enabling a feature has to reach the pod as a podRestart: --preview is a
// container argument, and a quickRestart respawns asd with the argv it was created with, so
// the server would get config keys it then refuses to parse.
func TestPreviewFeaturesTransitions(t *testing.T) {
	enabled := []string{asdbv1.PreviewFeatureIndexCheckpoint}

	testCases := []struct {
		name          string
		fromArgs      []string
		toArgs        []string
		restartWanted bool
	}{
		{
			name:          "enable on a running cluster",
			fromArgs:      previewFeaturesArgs(nil),
			toArgs:        previewFeaturesArgs(enabled),
			restartWanted: true,
		},
		{
			name:          "remove from the CR",
			fromArgs:      previewFeaturesArgs(enabled),
			toArgs:        previewFeaturesArgs(nil),
			restartWanted: true,
		},
		{
			name:          "unchanged",
			fromArgs:      previewFeaturesArgs(enabled),
			toArgs:        previewFeaturesArgs(enabled),
			restartWanted: false,
		},
		{
			name:          "never enabled",
			fromArgs:      previewFeaturesArgs(nil),
			toArgs:        previewFeaturesArgs(nil),
			restartWanted: false,
		},
		{
			// A cosmetic CR edit must not restart the cluster.
			name:          "reordered in the CR",
			fromArgs:      previewFeaturesArgs([]string{"another-feature", asdbv1.PreviewFeatureIndexCheckpoint}),
			toArgs:        previewFeaturesArgs([]string{asdbv1.PreviewFeatureIndexCheckpoint, "another-feature"}),
			restartWanted: false,
		},
		{
			name:     "duplicate added in the CR",
			fromArgs: previewFeaturesArgs(enabled),
			toArgs: previewFeaturesArgs([]string{
				asdbv1.PreviewFeatureIndexCheckpoint, asdbv1.PreviewFeatureIndexCheckpoint}),
			restartWanted: false,
		},
		{
			name:          "a second feature added",
			fromArgs:      previewFeaturesArgs(enabled),
			toArgs:        previewFeaturesArgs([]string{asdbv1.PreviewFeatureIndexCheckpoint, "another-feature"}),
			restartWanted: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pod := podWithServerArgs(tc.fromArgs)
			assert.Equal(t, tc.restartWanted, isPreviewFeaturesUpdated(tc.toArgs, pod))
		})
	}
}

func TestIsPreviewFeaturesUpdated(t *testing.T) {
	args := []string{"--preview", asdbv1.PreviewFeatureIndexCheckpoint}

	testCases := []struct {
		name        string
		pod         *corev1.Pod
		desiredArgs []string
		want        bool
	}{
		{
			name:        "unset on both sides",
			pod:         podWithServerArgs(nil),
			desiredArgs: nil,
			want:        false,
		},
		{
			name:        "empty pod args match nil desired args",
			pod:         podWithServerArgs([]string{}),
			desiredArgs: nil,
			want:        false,
		},
		{
			name:        "same args",
			pod:         podWithServerArgs(args),
			desiredArgs: args,
			want:        false,
		},
		{
			name:        "feature added",
			pod:         podWithServerArgs(nil),
			desiredArgs: args,
			want:        true,
		},
		{
			name:        "feature removed",
			pod:         podWithServerArgs(args),
			desiredArgs: nil,
			want:        true,
		},
		{
			name:        "feature list changed",
			pod:         podWithServerArgs(args),
			desiredArgs: []string{"--preview", asdbv1.PreviewFeatureIndexCheckpoint + ",another"},
			want:        true,
		},
		{
			name: "no server container is not an update",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "sidecar"}},
				},
			},
			desiredArgs: args,
			want:        false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isPreviewFeaturesUpdated(tc.desiredArgs, tc.pod))
		})
	}
}

// TestUpdateReservedContainersEnv checks that updating a StatefulSet sets the same env vars as
// creating one, so a StatefulSet created by an older operator gets env vars added since.
func TestUpdateReservedContainersEnv(t *testing.T) {
	const stsName = "aerocluster-1"

	r := newDefaultReconciler(t)

	// As an operator without MY_POD_IPS created it, plus an env var added by hand.
	staleEnv := []corev1.EnvVar{
		newSTSEnvVar("MY_POD_IP", "status.podIP"),
		newSTSEnvVarStatic("ADDED_BY_HAND", "true"),
	}

	st := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: stsName},
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "user-init", Env: staleEnv},
						{Name: asdbv1.AerospikeInitContainerName, Env: staleEnv},
					},
					Containers: []corev1.Container{
						{Name: asdbv1.AerospikeServerContainerName, Env: staleEnv},
						{Name: "sidecar", Env: staleEnv},
					},
				},
			},
		},
	}

	r.updateReservedContainers(st)

	podSpec := &st.Spec.Template.Spec

	assert.Equal(t, r.podEnv(), podSpec.Containers[0].Env)
	assert.Equal(t, r.initContainerEnv(stsName), podSpec.InitContainers[1].Env)

	assert.Contains(t, podSpec.Containers[0].Env, newSTSEnvVar(podIPsEnvVar, "status.podIPs"))
	assert.Contains(t, podSpec.InitContainers[1].Env, newSTSEnvVar(podIPsEnvVar, "status.podIPs"))
	assert.Contains(t, podSpec.InitContainers[1].Env, newSTSEnvVarStatic("CONFIG_MAP_NAME", stsName))

	// Only the operator's own containers are touched.
	assert.Equal(t, staleEnv, podSpec.InitContainers[0].Env)
	assert.Equal(t, staleEnv, podSpec.Containers[1].Env)
}

func TestPodImagesMatchTemplate(t *testing.T) {
	const (
		oldServer  = "aerospike/aerospike-server-enterprise:8.1.0.0"
		newServer  = "aerospike/aerospike-server-enterprise:8.2.0.0"
		oldSidecar = "exporter:1.0"
		newSidecar = "exporter:2.0"
	)

	podWith := func(server, sidecar, init string) *corev1.Pod {
		return &corev1.Pod{Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: asdbv1.AerospikeServerContainerName, Image: server},
				{Name: "exporter", Image: sidecar},
			},
			InitContainers: []corev1.Container{{Name: asdbv1.AerospikeInitContainerName, Image: init}},
		}}
	}

	templateWith := func(server, sidecar, init string) *corev1.PodSpec {
		return &podWith(server, sidecar, init).Spec
	}

	tests := []struct {
		pod      *corev1.Pod
		template *corev1.PodSpec
		name     string
		want     bool
	}{
		{
			name:     "same images",
			pod:      podWith(oldServer, oldSidecar, "init:1"),
			template: templateWith(oldServer, oldSidecar, "init:1"),
			want:     true,
		},
		{
			name:     "server image differs",
			pod:      podWith(oldServer, oldSidecar, "init:1"),
			template: templateWith(newServer, oldSidecar, "init:1"),
			want:     false,
		},
		{
			name:     "sidecar image differs",
			pod:      podWith(oldServer, oldSidecar, "init:1"),
			template: templateWith(oldServer, newSidecar, "init:1"),
			want:     false,
		},
		{
			name:     "only aerospike-init image differs",
			pod:      podWith(oldServer, oldSidecar, "init:1"),
			template: templateWith(oldServer, oldSidecar, "init:2"),
			want:     true,
		},
		{
			name: "container removed from the template is ignored",
			pod:  podWith(oldServer, oldSidecar, "init:1"),
			template: &corev1.PodSpec{
				Containers: []corev1.Container{{Name: asdbv1.AerospikeServerContainerName, Image: oldServer}},
			},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, podImagesMatchTemplate(tc.pod, tc.template))
		})
	}
}

func TestIsParkedPodUpgrade(t *testing.T) {
	const (
		oldServer = "aerospike/aerospike-server-enterprise:8.1.0.0"
		newServer = "aerospike/aerospike-server-enterprise:8.2.0.0"
	)

	stsWithImage := func(image string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-1", Namespace: namespace},
			Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: asdbv1.AerospikeServerContainerName, Image: image}},
			}}},
		}
	}

	parkedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-1-0", Namespace: namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: asdbv1.AerospikeServerContainerName, Image: oldServer}},
		},
	}

	tests := []struct {
		sts       *appsv1.StatefulSet
		name      string
		specImage string
		want      bool
	}{
		{
			name:      "parked for a restart, image changed before the delete: StatefulSet still old",
			specImage: newServer,
			sts:       stsWithImage(oldServer),
			want:      false,
		},
		{
			name:      "parked for an upgrade, image reverted before the delete: StatefulSet already new",
			specImage: oldServer,
			sts:       stsWithImage(newServer),
			want:      true,
		},
		{
			name:      "StatefulSet not readable: falls back to spec.image",
			specImage: newServer,
			want:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			aeroCluster := newTestAerospikeCluster(namespace, clusterName)
			aeroCluster.Spec.Image = tc.specImage

			var objects []client.Object
			if tc.sts != nil {
				objects = append(objects, tc.sts)
			}

			r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{}, objects...)
			rackState := &RackState{Rack: &aeroCluster.Spec.RackConfig.Racks[0], Size: 1}

			assert.Equal(t, tc.want, r.isParkedPodUpgrade(context.Background(), rackState, parkedPod))
		})
	}
}
