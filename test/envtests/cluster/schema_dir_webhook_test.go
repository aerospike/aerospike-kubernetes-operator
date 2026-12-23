package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/configschema"
	testCluster "github.com/aerospike/aerospike-kubernetes-operator/v4/test/cluster"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/envtests"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/testutil"
)

// Config schema images provide the schemas of exact server image tags. Several tags of
// the same server version load side by side, each cluster is validated against the
// schema of its own server image tag, and any other tag gets none of them.
var _ = Describe("Config schema images", func() {
	const (
		clusterName = "schema-dir"

		// Server image tags of a version that will never get a built-in schema, as CI
		// tags them and as their schema files name them.
		version = "8.1.77.0"
		devTag  = version + "-17-gaaaaaaa_20261217T112116Z"
		nextTag = version + "-42_20261217T112116Z"
		// The Ubuntu and UBI images of a branch build, whose timestamps differ, and the
		// same build rebuilt later, which no schema file covers.
		branchUbuntu  = "SERVER-3024-legacy-schema-image-" + version + "-48-gd2680ddb5-1_20261217T112116Z"
		branchUBI     = "SERVER-3024-legacy-schema-image-" + version + "-48-gd2680ddb5-1_20261217T112030Z"
		branchRebuilt = "SERVER-3024-legacy-schema-image-" + version + "-48-gd2680ddb5-1_20261218T000000Z"

		newParam    = "dev-build-parameter"
		newPreview  = "dev-build-preview"
		fromImage   = "is validated against the config schema from its config schema image"
		unsupported = "failed to get aerospike config schema for version " + version + ": unsupported version"

		// A built-in legacy schema to build the dev builds' schemas from.
		builtInSchemaFile = "pkg/configschema/schemas/json/aerospike/8.1.2.json"
	)

	ctx := context.TODO()
	clusterNamespacedName := uniqueNamespacedName(clusterName)

	// legacySchema returns the built-in schema, with newParam added to the service
	// section when withNewParam is set, which is what a schema-only dev build publishes.
	legacySchema := func(withNewParam bool) []byte {
		projectRoot, err := testutil.GetGitRepoRootPath()
		Expect(err).NotTo(HaveOccurred())

		content, err := os.ReadFile(filepath.Join(projectRoot, builtInSchemaFile))
		Expect(err).NotTo(HaveOccurred())

		if !withNewParam {
			return content
		}

		// The schema has ranges up to the uint64 maximum, which a float64 cannot hold.
		var schema map[string]interface{}

		decoder := json.NewDecoder(bytes.NewReader(content))
		decoder.UseNumber()
		Expect(decoder.Decode(&schema)).To(Succeed())

		service := schema["properties"].(map[string]interface{})["service"].(map[string]interface{})
		service["properties"].(map[string]interface{})[newParam] = map[string]interface{}{
			"type": "boolean", "default": false, "dynamic": true, "enterpriseOnly": false,
		}

		out, err := json.Marshal(schema)
		Expect(err).NotTo(HaveOccurred())

		return out
	}

	clusterOn := func(tag string) *asdbv1.AerospikeCluster {
		return testCluster.CreateAerospikeClusterPost640(
			clusterNamespacedName, 1, testutil.GetEnterpriseImage(tag),
		)
	}

	withNewParam := func(aeroCluster *asdbv1.AerospikeCluster) *asdbv1.AerospikeCluster {
		aeroCluster.Spec.AerospikeConfig.Value["service"].(map[string]interface{})[newParam] = true

		return aeroCluster
	}

	create := func(aeroCluster *asdbv1.AerospikeCluster) error {
		envtests.GlobalWarnings.Reset()

		return envtests.WarningK8sClient.Create(ctx, aeroCluster)
	}

	update := func(change func(*asdbv1.AerospikeCluster)) error {
		current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
		Expect(err).NotTo(HaveOccurred())

		change(current)

		envtests.GlobalWarnings.Reset()

		return envtests.WarningK8sClient.Update(ctx, current)
	}

	expectRejected := func(err error, substrings ...string) {
		Expect(err).To(HaveOccurred())

		envtests.NewStatusErrorMatcher().
			WithMessageSubstrings(append([]string{testutil.WebhookErrorPrefix}, substrings...)...).
			Validate(err)
	}

	// The operator reads the directory once at startup, so each spec starts the schemas
	// over with the tags' files in place, named the way a config schema image names them.
	// Only the next and the branch builds' schemas have newParam.
	BeforeEach(func() {
		GinkgoT().Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "")

		dir := GinkgoT().TempDir()

		for tag, schema := range map[string][]byte{
			devTag:       legacySchema(false),
			nextTag:      legacySchema(true),
			branchUbuntu: legacySchema(true),
			branchUBI:    legacySchema(true),
		} {
			name := "aerospike_config_schema_" + tag + "_legacy.json"
			Expect(os.WriteFile(filepath.Join(dir, name), schema, 0o600)).To(Succeed())
		}

		Expect(configschema.Init(logr.Discard(), dir)).To(Succeed())

		DeferCleanup(func() {
			Expect(configschema.Init(logr.Discard(), "")).To(Succeed())
		})
	})

	AfterEach(func() {
		deleteCluster(ctx, clusterNamespacedName)
	})

	It("validates each tag against its own schema", func() {
		Expect(create(withNewParam(clusterOn(nextTag)))).To(Succeed())
		Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(nextTag + " " + fromImage)))

		deleteCluster(ctx, clusterNamespacedName)

		expectRejected(create(withNewParam(clusterOn(devTag))), newParam)
	})

	It("finds the Ubuntu and the UBI image of a branch build by their exact tags", func() {
		for _, tag := range []string{branchUbuntu, branchUBI} {
			Expect(create(withNewParam(clusterOn(tag)))).To(Succeed())
			Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(tag + " " + fromImage)))

			deleteCluster(ctx, clusterNamespacedName)
		}
	})

	It("rejects the same build rebuilt with another timestamp", func() {
		expectRejected(create(clusterOn(branchRebuilt)), unsupported)
	})

	It("upgrades from a release line build to a branch build", func() {
		Expect(create(withNewParam(clusterOn(nextTag)))).To(Succeed())

		Expect(update(func(c *asdbv1.AerospikeCluster) {
			c.Spec.Image = testutil.GetEnterpriseImage(branchUbuntu)
		})).To(Succeed())
	})

	It("keeps a released version on its built-in schema", func() {
		expectRejected(create(withNewParam(clusterOn(""))), newParam)
	})

	It("passes an unknown preview feature for a tag with an image", func() {
		aeroCluster := clusterOn(nextTag)
		aeroCluster.Spec.PreviewFeatures = []string{newPreview}

		Expect(create(aeroCluster)).To(Succeed())
		Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(SatisfyAll(
			ContainSubstring(newPreview), ContainSubstring("passing it to the server unchecked"),
		)))
	})

	It("upgrades from one build to the next, and back", func() {
		Expect(create(clusterOn(devTag))).To(Succeed())

		// The new parameter is only valid once the cluster moves to the next build.
		expectRejected(update(func(c *asdbv1.AerospikeCluster) { withNewParam(c) }), newParam)

		Expect(update(func(c *asdbv1.AerospikeCluster) {
			c.Spec.Image = testutil.GetEnterpriseImage(nextTag)
			withNewParam(c)
		})).To(Succeed())

		// Back to the first build, which needs the parameter gone again.
		expectRejected(update(func(c *asdbv1.AerospikeCluster) {
			c.Spec.Image = testutil.GetEnterpriseImage(devTag)
		}), newParam)

		Expect(update(func(c *asdbv1.AerospikeCluster) {
			c.Spec.Image = testutil.GetEnterpriseImage(devTag)
			delete(c.Spec.AerospikeConfig.Value["service"].(map[string]interface{}), newParam)
		})).To(Succeed())
	})

	It("rejects an upgrade to a tag that has no schema file of its own", func() {
		Expect(create(clusterOn(devTag))).To(Succeed())

		expectRejected(update(func(c *asdbv1.AerospikeCluster) {
			c.Spec.Image = testutil.GetEnterpriseImage(branchRebuilt)
		}), version, "unsupported")
	})
})
