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
	"maps"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test"
	testCluster "github.com/aerospike/aerospike-kubernetes-operator/v4/test/cluster"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/envtests"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/testutil"
)

// Minimal TLS network config and operator cert for webhook tests (cluster package helpers are unexported).
func networkTLSConfigForTest() map[string]interface{} {
	return map[string]interface{}{
		"service": map[string]interface{}{
			"tls-name": "aerospike-a-0.test-runner",
			"tls-port": 4333,
			"port":     3000,
		},
		"fabric": map[string]interface{}{
			"tls-name": "aerospike-a-0.test-runner",
			"tls-port": 3011,
			"port":     3001,
		},
		"heartbeat": map[string]interface{}{
			"tls-name": "aerospike-a-0.test-runner",
			"tls-port": 3012,
			"port":     3002,
		},
		"tls": []interface{}{
			map[string]interface{}{
				"name":      "aerospike-a-0.test-runner",
				"cert-file": "/etc/aerospike/secret/svc_cluster_chain.pem",
				"key-file":  "/etc/aerospike/secret/svc_key.pem",
				"ca-file":   "/etc/aerospike/secret/cacert.pem",
			},
		},
	}
}

// networkTLSConfigCertOnlyForTest is like networkTLSConfigForTest but omits key-file (invalid).
func networkTLSConfigCertOnlyForTest() map[string]interface{} {
	cfg := networkTLSConfigForTest()
	tlsList := cfg["tls"].([]interface{})
	first := maps.Clone(tlsList[0].(map[string]interface{}))
	delete(first, "key-file")
	cfg["tls"] = []interface{}{first}

	return cfg
}

// networkTLSConfigKeyOnlyForTest is like networkTLSConfigForTest but omits cert-file (invalid).
func networkTLSConfigKeyOnlyForTest() map[string]interface{} {
	cfg := networkTLSConfigForTest()
	tlsList := cfg["tls"].([]interface{})
	first := maps.Clone(tlsList[0].(map[string]interface{}))
	delete(first, "cert-file")
	cfg["tls"] = []interface{}{first}

	return cfg
}

// networkTLSConfigSecondTLSEntryCertOnlyForTest appends a second tls stanza missing key-file (invalid).
func networkTLSConfigSecondTLSEntryCertOnlyForTest() map[string]interface{} {
	cfg := networkTLSConfigForTest()
	tlsList := cfg["tls"].([]interface{})
	first := maps.Clone(tlsList[0].(map[string]interface{}))
	second := map[string]interface{}{
		"name":      "aerospike-a-0.test-runner-secondary",
		"cert-file": "/etc/aerospike/secret/svc_cluster_chain.pem",
		"ca-file":   "/etc/aerospike/secret/cacert.pem",
	}
	cfg["tls"] = []interface{}{first, second}

	return cfg
}

// networkTLSConfigSecondTLSEntryKeyOnlyForTest appends a second tls stanza missing cert-file (invalid).
func networkTLSConfigSecondTLSEntryKeyOnlyForTest() map[string]interface{} {
	cfg := networkTLSConfigForTest()
	tlsList := cfg["tls"].([]interface{})
	first := maps.Clone(tlsList[0].(map[string]interface{}))
	second := map[string]interface{}{
		"name":     "aerospike-a-0.test-runner-secondary",
		"key-file": "/etc/aerospike/secret/svc_key.pem",
		"ca-file":  "/etc/aerospike/secret/cacert.pem",
	}
	cfg["tls"] = []interface{}{first, second}

	return cfg
}

// networkTLSConfigSecondTLSEntryCAFileOnly appends a second tls stanza with only ca-file (no cert-file/key-file).
func networkTLSConfigSecondTLSEntryCAFileOnly() map[string]interface{} {
	cfg := networkTLSConfigForTest()
	tlsList := cfg["tls"].([]interface{})
	first := maps.Clone(tlsList[0].(map[string]interface{}))
	second := map[string]interface{}{
		"name":    "aerospike-a-0.test-runner-secondary",
		"ca-file": "/etc/aerospike/secret/cacert.pem",
	}
	cfg["tls"] = []interface{}{first, second}

	return cfg
}

// networkTLSConfigSecondTLSEntryCAPathOnly appends a second tls stanza with only ca-path (no cert-file/key-file).
func networkTLSConfigSecondTLSEntryCAPathOnly() map[string]interface{} {
	cfg := networkTLSConfigForTest()
	tlsList := cfg["tls"].([]interface{})
	first := maps.Clone(tlsList[0].(map[string]interface{}))
	second := map[string]interface{}{
		"name":    "aerospike-a-0.test-runner-secondary",
		"ca-path": "/etc/aerospike/secret/cacerts",
	}
	cfg["tls"] = []interface{}{first, second}

	return cfg
}

// fipsTestImage is the UBI enterprise image at the first server version that accepts service.enforce-fips.
var fipsTestImage = testutil.BaseEnterpriseImage + "-ubi:8.2.1.0"

// enforceFIPSRackConfig returns a rack aerospikeConfig that sets service.enforce-fips to true.
func enforceFIPSRackConfig() *asdbv1.AerospikeConfigSpec {
	return &asdbv1.AerospikeConfigSpec{
		Value: map[string]interface{}{
			asdbv1.ConfKeyService: map[string]interface{}{
				asdbv1.ConfKeyEnforceFIPS: true,
			},
		},
	}
}

// tlsCertKeyParityWebhookSubstrings matches admission errors for pkg/validation cert-file/key-file parity (KO-537).
var tlsCertKeyParityWebhookSubstrings = []string{
	"\"vaerospikecluster.kb.io\"",
	"must be set together in tlsConf",
	"cert-file",
	"key-file",
}

func adminOperatorCertForTest() *asdbv1.AerospikeOperatorClientCertSpec {
	return &asdbv1.AerospikeOperatorClientCertSpec{
		AerospikeOperatorCertSource: asdbv1.AerospikeOperatorCertSource{
			SecretCertSource: &asdbv1.AerospikeSecretCertSource{
				SecretName:         "aerospike-secret",
				CaCertsFilename:    "cacert.pem",
				ClientCertFilename: "admin_chain.pem",
				ClientKeyFilename:  "admin_key.pem",
			},
		},
	}
}

// expectDeployFailsACWebhook expects admission create to fail with the given message substrings.
func expectDeployFailsACWebhook(ctx context.Context, cluster *asdbv1.AerospikeCluster, subs ...string) {
	err := envtests.K8sClient.Create(ctx, cluster)
	Expect(err).To(HaveOccurred())

	envtests.NewStatusErrorMatcher().WithMessageSubstrings(subs...).Validate(err)
}

// profilerRoleForWebhookTest matches namespace "test" from CreateDummyAerospikeCluster.
func profilerRoleForWebhookTest() []asdbv1.AerospikeRoleSpec {
	return []asdbv1.AerospikeRoleSpec{
		{
			Name:       "profiler",
			Privileges: []string{"read-write.test", "read.test"},
		},
	}
}

// validAccessControlForDeployPositive mirrors test/cluster Try ValidAccessControl; privileges use
// namespace "test" to match CreateDummyAerospikeCluster rack namespace config.
func validAccessControlForDeployPositive() *asdbv1.AerospikeAccessControlSpec {
	return &asdbv1.AerospikeAccessControlSpec{
		Roles: []asdbv1.AerospikeRoleSpec{
			{
				Name: "profiler",
				Privileges: []string{
					"read-write.test",
					"read.test",
					"sindex-admin",
					"truncate.test",
					"udf-admin",
				},
				Whitelist: []string{"8.8.0.0/16"},
			},
		},
		Users: []asdbv1.AerospikeUserSpec{
			{
				Name:       "admin",
				SecretName: test.AuthSecretName,
				Roles: []string{
					"sys-admin",
					"user-admin",
					"truncate",
					"sindex-admin",
					"udf-admin",
				},
			},
			{
				Name:       "profileUser",
				SecretName: test.AuthSecretName,
				Roles:      []string{"profiler"},
			},
		},
	}
}

// backupRestoreUserAccessControl has an ABS user holding the backup-restore predefined roles.
func backupRestoreUserAccessControl() *asdbv1.AerospikeAccessControlSpec {
	return &asdbv1.AerospikeAccessControlSpec{
		Users: []asdbv1.AerospikeUserSpec{
			{
				Name:       "admin",
				SecretName: test.AuthSecretName,
				Roles:      []string{"sys-admin", "user-admin"},
			},
			{
				Name:       "absuser",
				SecretName: test.AuthSecretName,
				Roles:      []string{"read", "backup-admin", "restore-admin"},
			},
		},
	}
}

// validAccessControlForDeployPositiveQuota mirrors test/cluster Try ValidAccessControlQuota.
func validAccessControlForDeployPositiveQuota() *asdbv1.AerospikeAccessControlSpec {
	return &asdbv1.AerospikeAccessControlSpec{
		Roles: []asdbv1.AerospikeRoleSpec{
			{
				Name: "profiler",
				Privileges: []string{
					"read-write.test",
					"read.test",
				},
				Whitelist: []string{
					"8.8.0.0/16",
				},
				ReadQuota:  1,
				WriteQuota: 1,
			},
		},
		Users: []asdbv1.AerospikeUserSpec{
			{
				Name:       "admin",
				SecretName: test.AuthSecretName,
				Roles: []string{
					"sys-admin",
					"user-admin",
				},
			},
			{
				Name:       "profileUser",
				SecretName: test.AuthSecretName,
				Roles:      []string{"profiler"},
			},
		},
	}
}

var _ = Describe("AerospikeCluster access control validation (envtests)", func() {
	const (
		accessControlClusterName = "access-control-cluster"
	)

	ctx := context.TODO()
	clusterNamespacedName := uniqueNamespacedName(accessControlClusterName)

	Context("Deploy validation", func() {
		AfterEach(func() {
			deleteCluster(ctx, clusterNamespacedName)
		})

		Context("spec.aerospikeAccessControl (validation)", func() {
			Context("negative", func() {
				It("fails when security is disabled but access control is specified", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					delete(aeroCluster.Spec.AerospikeConfig.Value, asdbv1.ConfKeySecurity)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"security is disabled but access control is specified").
						Validate(err)
				})

				It("fails when admin user is missing the user-admin role", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl.Users[0].Roles = []string{
						"sys-admin",
						"read-write",
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "no admin user with required roles", testutil.WebhookErrorPrefix)
				})

				It("fails when admin user is missing with required roles", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "aerospike",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin"},
							},
							{
								Name:       "other",
								SecretName: test.AuthSecretName,
								Roles:      []string{"read"},
							},
						},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "no admin user with required roles", testutil.WebhookErrorPrefix)
				})
			})

			Context("positive", func() {
				It("allows deploy with valid roles and users", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = validAccessControlForDeployPositive()

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())
				})

				It("allows deploy with enforce-fips true and PKIOnly users", func() {
					aeroCluster := testCluster.CreatePKIAuthEnabledCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.Image = fipsTestImage
					serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					serviceConf[asdbv1.ConfKeyEnforceFIPS] = true

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())
				})

				DescribeTable("allows enforce-fips",
					func(mutate func(aeroCluster *asdbv1.AerospikeCluster)) {
						aeroCluster := testCluster.CreatePKIAuthEnabledCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.Image = fipsTestImage
						mutate(aeroCluster)

						Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
					},
					Entry("true without access control", func(aeroCluster *asdbv1.AerospikeCluster) {
						aeroCluster.Spec.AerospikeAccessControl = nil
						delete(aeroCluster.Spec.AerospikeConfig.Value, asdbv1.ConfKeySecurity)
						serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
						serviceConf[asdbv1.ConfKeyEnforceFIPS] = true
					}),
					// An unset enforce-fips counts as false, so the racks have the same value.
					Entry("false in one rack and unset in another", func(aeroCluster *asdbv1.AerospikeCluster) {
						aeroCluster.Spec.RackConfig.Racks = []asdbv1.Rack{
							{ID: 1},
							{
								ID: 2,
								InputAerospikeConfig: &asdbv1.AerospikeConfigSpec{
									Value: map[string]interface{}{
										asdbv1.ConfKeyService: map[string]interface{}{
											asdbv1.ConfKeyEnforceFIPS: false,
										},
									},
								},
							},
						}
					}),
				)

				It("allows Internal users when every rack overrides enforce-fips to false", func() {
					accessControl := &asdbv1.AerospikeAccessControlSpec{
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:     "admin",
								AuthMode: asdbv1.AerospikeAuthModePKIOnly,
								Roles:    []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "user01",
								AuthMode:   asdbv1.AerospikeAuthModeInternal,
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin"},
							},
						},
					}

					aeroCluster := testCluster.GetPKIAuthAerospikeClusterWithAccessControl(
						clusterNamespacedName, 2, accessControl,
					)
					aeroCluster.Spec.Image = fipsTestImage
					serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					serviceConf[asdbv1.ConfKeyEnforceFIPS] = true

					// Rack configs are the effective configs, so no node runs with enforce-fips.
					disableFIPS := func() *asdbv1.AerospikeConfigSpec {
						return &asdbv1.AerospikeConfigSpec{
							Value: map[string]interface{}{
								asdbv1.ConfKeyService: map[string]interface{}{
									asdbv1.ConfKeyEnforceFIPS: false,
								},
							},
						}
					}
					aeroCluster.Spec.RackConfig.Racks = []asdbv1.Rack{
						{ID: 1, InputAerospikeConfig: disableFIPS()},
						{ID: 2, InputAerospikeConfig: disableFIPS()},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())
				})

				It("allows privilege scoped to a rack-only in-memory namespace", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					// Rack 2 adds an extra in-memory namespace "ccff" via InputAerospikeConfig.
					// The merge logic appends it to the global "test" namespace list, so
					// rack 2's effective config ends up with both "test" and "ccff".
					aeroCluster.Spec.RackConfig.Racks = []asdbv1.Rack{
						{ID: 1},
						{
							ID: 2,
							InputAerospikeConfig: &asdbv1.AerospikeConfigSpec{
								Value: map[string]interface{}{
									asdbv1.ConfKeyNamespace: []interface{}{
										map[string]interface{}{
											"name":               "ccff",
											"replication-factor": 1,
											asdbv1.ConfKeyStorageEngine: map[string]interface{}{
												"type":      "memory",
												"data-size": 1073741824,
											},
										},
									},
								},
							},
						},
					}
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "rack-ns-reader",
								Privileges: []string{"read.ccff"},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "user",
								SecretName: test.AuthSecretName,
								Roles:      []string{"rack-ns-reader"},
							},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())
				})

				It("allows deploy with role quotas when security.enable-quotas is true", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeySecurity] = map[string]interface{}{
						"enable-quotas": true,
					}
					aeroCluster.Spec.AerospikeAccessControl = validAccessControlForDeployPositiveQuota()

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())
				})
			})
		})

		Context("spec.aerospikeAccessControl (roles)", func() {
			Context("negative", func() {
				It("fails on duplicate custom role definitions", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{Name: "profiler", Privileges: []string{"read-write.test", "read.test"}},
							{Name: "profiler", Privileges: []string{"read-write.test", "read.test"}},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix,
							"Duplicate value:",
							"{\"name\":\"profiler\"}").
						Validate(err)
				})

				DescribeTable("fails on invalid custom role name",
					func(invalidRoleName string, msgSubs []string) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
							Roles: []asdbv1.AerospikeRoleSpec{
								{
									Name:       invalidRoleName,
									Privileges: []string{"read-write.test", "read.test"},
								},
							},
							Users: []asdbv1.AerospikeUserSpec{
								{
									Name:       "aerospike",
									SecretName: test.AuthSecretName,
									Roles:      []string{"sys-admin"},
								},
								{
									Name:       "profileUser",
									SecretName: test.AuthSecretName,
									Roles:      []string{"profiler"},
								},
							},
						}

						expectDeployFailsACWebhook(ctx, aeroCluster, msgSubs...)
					},
					Entry("empty string", "",
						[]string{"name in body should be at least 1 chars long",
							testutil.CRDSchemaErrorPrefix}),
					Entry("whitespace only", "    ", []string{"role name cannot be empty",
						testutil.WebhookErrorPrefix}),
					Entry("exceeds max length", strings.Repeat("a", 64),
						[]string{"aerospikeAccessControl.roles", "63", testutil.CRDSchemaErrorPrefix}),
					Entry("colon in role name", "aerospike:user", []string{"cannot contain", ":",
						testutil.WebhookErrorPrefix}),
					Entry("semicolon in role name", "aerospike;user", []string{"cannot contain", ";",
						testutil.WebhookErrorPrefix}),
				)

				It("fails when attempting to define a predefined role", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "sys-admin",
								Privileges: []string{"read-write.test", "read.test"},
								Whitelist:  []string{"8.8.0.0/16"},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin"},
							},
						},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "cannot create or modify predefined role",
						testutil.WebhookErrorPrefix)
				})

				It("fails on duplicate privilege in a role", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name: "profiler",
								Privileges: []string{
									"read-write.test",
									"read-write.test",
									"read.test",
								},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix,
							"Duplicate value: \"read-write.test\"").
						Validate(err)
				})

				It("fails on duplicate whitelist entry for a role", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "profiler",
								Privileges: []string{"read-write.test", "read.test"},
								Whitelist:  []string{"8.8.0.0/16", "8.8.0.0/16"},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix,
							"Duplicate value: \"8.8.0.0/16\"").
						Validate(err)
				})

				It("fails on invalid CIDR in role whitelist", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "profiler",
								Privileges: []string{"read-write.test", "read.test"},
								Whitelist:  []string{"8.8.8.8/16"},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "invalid whitelist", testutil.WebhookErrorPrefix)
				})

				DescribeTable("fails on invalid role whitelist entry",
					func(invalidWhitelist string, msgSubs []string) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
							Roles: []asdbv1.AerospikeRoleSpec{
								{
									Name:       "profiler",
									Privileges: []string{"read-write.test", "read.test"},
									Whitelist:  []string{invalidWhitelist},
								},
							},
							Users: []asdbv1.AerospikeUserSpec{
								{
									Name:       "aerospike",
									SecretName: test.AuthSecretName,
									Roles:      []string{"sys-admin"},
								},
								{
									Name:       "profileUser",
									SecretName: test.AuthSecretName,
									Roles:      []string{"profiler"},
								},
							},
						}

						expectDeployFailsACWebhook(ctx, aeroCluster, msgSubs...)
					},
					Entry("empty string", "", []string{"invalid whitelist", testutil.WebhookErrorPrefix}),
					Entry("whitespace only", "    ", []string{"invalid whitelist", testutil.WebhookErrorPrefix}),
					Entry("exceeds reasonable address length", strings.Repeat("x", 64),
						[]string{"invalid whitelist", testutil.WebhookErrorPrefix}),
				)

				It("fails when privilege references a namespace not in config", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "profiler",
								Privileges: []string{"read-write.missingNs", "read.test"},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "missingNs", "not configured", testutil.WebhookErrorPrefix)
				})

				It("fails when privilege references a namespace absent from all rack effective configs", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					// Two explicit racks; neither introduces "ghostNs".
					aeroCluster.Spec.RackConfig.Racks = []asdbv1.Rack{
						{ID: 1},
						{ID: 2},
					}
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "profiler",
								Privileges: []string{"read.ghostNs"},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "ghostNs", "not configured")
				})

				It("fails when namespace-scoped privilege has an empty set name", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "profiler",
								Privileges: []string{"read-write.test.", "read.test"},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}
					expectDeployFailsACWebhook(ctx, aeroCluster,
						"role 'profiler' has invalid privilege",
						"read-write.test.",
						"invalid set name",
						testutil.WebhookErrorPrefix)
				})

				It("fails on unknown privilege string", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "profiler",
								Privileges: []string{"read-write.test", "read.test", "non-existent"},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "invalid privilege", "non-existent", testutil.WebhookErrorPrefix)
				})

				It("fails when a global-only privilege uses namespace scope", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "profiler",
								Privileges: []string{"read-write.test", "read.test", "sys-admin.test"},
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "namespace or set scope", "sys-admin.test",
						testutil.WebhookErrorPrefix)
				})

				It("fails when role quotas are set but security enable-quotas is not configured", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "profiler",
								Privileges: []string{"read-write.test", "read.test"},
								ReadQuota:  1,
								WriteQuota: 1,
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "u1",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster,
						"invalid aerospike.security conf.", "enable-quotas: not present", testutil.WebhookErrorPrefix)
				})
			})
		})

		Context("spec.aerospikeAccessControl (users)", func() {
			Context("negative", func() {
				It("fails when PKIOnly authMode is used with Enterprise image below 8.1.0.0", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(clusterNamespacedName, 2,
						testutil.GetEnterpriseImage(testutil.Pre810EnterpriseImage))
					aeroCluster.Spec.AerospikeAccessControl.Users[0].AuthMode = asdbv1.AerospikeAuthModePKIOnly
					aeroCluster.Spec.AerospikeAccessControl.Users[0].SecretName = ""
					errPre810 := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(errPre810).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"PKIOnly authMode requires Enterprise Edition version 8.1.0.0 or later").
						Validate(errPre810)
				})

				It("fails if FE and auth mode of all users is not set to PKIOnly", func() {
					accessControl := &asdbv1.AerospikeAccessControlSpec{
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:     "admin",
								AuthMode: asdbv1.AerospikeAuthModePKIOnly,
								Roles:    []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "user01",
								AuthMode:   asdbv1.AerospikeAuthModeInternal,
								SecretName: test.AuthSecretName,
								Roles: []string{
									"sys-admin",
									"user-admin",
								},
							},
						},
					}

					aeroCluster := testCluster.GetPKIAuthAerospikeClusterWithAccessControl(
						clusterNamespacedName, 2, accessControl,
					)
					aeroCluster.Spec.Image = testutil.LatestFederalImage

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"authMode for all users must be PKI with Federal Edition").
						Validate(err)
				})

				It("fails if enforce-fips is true and auth mode of all users is not set to PKIOnly", func() {
					accessControl := &asdbv1.AerospikeAccessControlSpec{
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:     "admin",
								AuthMode: asdbv1.AerospikeAuthModePKIOnly,
								Roles:    []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "user01",
								AuthMode:   asdbv1.AerospikeAuthModeInternal,
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin"},
							},
						},
					}

					aeroCluster := testCluster.GetPKIAuthAerospikeClusterWithAccessControl(
						clusterNamespacedName, 2, accessControl,
					)
					aeroCluster.Spec.Image = fipsTestImage
					serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					serviceConf[asdbv1.ConfKeyEnforceFIPS] = true

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"authMode for all users must be PKIOnly when service.enforce-fips is true").
						Validate(err)
				})

				It("fails if enforce-fips is true in rack configs and auth mode of a user is not PKIOnly", func() {
					accessControl := &asdbv1.AerospikeAccessControlSpec{
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:     "admin",
								AuthMode: asdbv1.AerospikeAuthModePKIOnly,
								Roles:    []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "user01",
								AuthMode:   asdbv1.AerospikeAuthModeInternal,
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin"},
							},
						},
					}

					aeroCluster := testCluster.GetPKIAuthAerospikeClusterWithAccessControl(
						clusterNamespacedName, 2, accessControl,
					)
					aeroCluster.Spec.Image = fipsTestImage
					aeroCluster.Spec.RackConfig.Racks = []asdbv1.Rack{
						{ID: 1, InputAerospikeConfig: enforceFIPSRackConfig()},
						{ID: 2, InputAerospikeConfig: enforceFIPSRackConfig()},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"authMode for all users must be PKIOnly when service.enforce-fips is true").
						Validate(err)
				})

				It("fails if enforce-fips is true in only one rack", func() {
					aeroCluster := testCluster.CreatePKIAuthEnabledCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.Image = fipsTestImage
					aeroCluster.Spec.RackConfig.Racks = []asdbv1.Rack{
						{ID: 1},
						{ID: 2, InputAerospikeConfig: enforceFIPSRackConfig()},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"enforce-fips value should be same across all racks").
						Validate(err)
				})

				It("fails if enforce-fips is true with a non-UBI enterprise image", func() {
					aeroCluster := testCluster.CreatePKIAuthEnabledCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.Image = testutil.BaseEnterpriseImage + ":8.2.1.0"
					serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					serviceConf[asdbv1.ConfKeyEnforceFIPS] = true

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"service.enforce-fips can be true only with a UBI enterprise image").
						Validate(err)
				})

				It("fails if enforce-fips is set on a server version without it", func() {
					aeroCluster := testCluster.CreatePKIAuthEnabledCluster(clusterNamespacedName, 2)
					// enforce-fips was added in 8.2.1, so the 8.2.0 schema rejects it.
					aeroCluster.Spec.Image = testutil.BaseEnterpriseImage + ":8.2.0.0"
					serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					serviceConf[asdbv1.ConfKeyEnforceFIPS] = true

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"Additional property enforce-fips is not allowed").
						Validate(err)
				})

				It("fails when PKIOnly user has secretName set", func() {
					aeroCluster := testCluster.CreatePKIAuthEnabledCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl.Users[0].SecretName = test.AuthSecretName

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"user admin cannot set secretName when authMode is PKIOnly").
						Validate(err)
				})

				It("fails when PKIOnly authMode is used without mTLS cluster", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl.Users[0].AuthMode = asdbv1.AerospikeAuthModePKIOnly
					aeroCluster.Spec.AerospikeAccessControl.Users[0].SecretName = ""

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"PKIOnly authMode requires Aerospike cluster to be mTLS enabled").
						Validate(err)
				})

				It("fails on duplicate user entries", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "bob",
								SecretName: test.AuthSecretName,
								Roles:      []string{"read"},
							},
							{
								Name:       "bob",
								SecretName: test.AuthSecretName,
								Roles:      []string{"read"},
							},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix,
							"Duplicate value:", "{\"name\":\"bob\"}").
						Validate(err)
				})

				It("fails on duplicate role assignment for a user", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl.Users[0].Roles = []string{
						"sys-admin",
						"user-admin",
						"sys-admin",
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix,
							"Duplicate value: \"sys-admin\"").
						Validate(err)
				})

				It("fails when a user references a role that does not exist", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: profilerRoleForWebhookTest(),
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "profileUser",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler", "missingRole"},
							},
						},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "non-existent role", "missingRole", testutil.WebhookErrorPrefix)
				})

				DescribeTable("fails when a non-PKI user has an invalid secret name",
					func(invalidSecretName string) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
							Roles: profilerRoleForWebhookTest(),
							Users: []asdbv1.AerospikeUserSpec{
								{
									Name:       "aerospike",
									SecretName: test.AuthSecretName,
									Roles:      []string{"sys-admin"},
								},
								{
									Name:       "profileUser",
									SecretName: invalidSecretName,
									Roles:      []string{"profiler"},
								},
							},
						}

						expectDeployFailsACWebhook(ctx, aeroCluster, "empty secret name", testutil.WebhookErrorPrefix)
					},
					Entry("empty string", ""),
					Entry("whitespace only", "   "),
				)

				DescribeTable("fails on invalid username",
					func(invalidUserName string, msgSubs []string) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
							Roles: profilerRoleForWebhookTest(),
							Users: []asdbv1.AerospikeUserSpec{
								{
									Name:       "aerospike",
									SecretName: test.AuthSecretName,
									Roles:      []string{"sys-admin"},
								},
								{
									Name:       invalidUserName,
									SecretName: test.AuthSecretName,
									Roles:      []string{"profiler"},
								},
							},
						}

						expectDeployFailsACWebhook(ctx, aeroCluster, msgSubs...)
					},
					Entry("empty string", "",
						[]string{"name in body should be at least 1 chars long",
							testutil.CRDSchemaErrorPrefix}),
					Entry("whitespace only", "    ", []string{"username cannot be empty", testutil.WebhookErrorPrefix}),
					Entry("exceeds max length", strings.Repeat("u", 64), []string{"aerospikeAccessControl.users", "63",
						testutil.CRDSchemaErrorPrefix}),
					Entry("colon in username", "aerospike:user", []string{"cannot contain", ":", testutil.WebhookErrorPrefix}),
					Entry("semicolon in username", "aerospike;user", []string{"cannot contain", ";", testutil.WebhookErrorPrefix}),
				)
			})
		})

		Context("spec.aerospikeAccessControl (backup-restore roles)", func() {
			Context("positive", func() {
				It("allows backup-admin and restore-admin roles and privileges when backup-restore preview is enabled, "+
					"and rejects removing the preview while a role holds them",
					func() {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureBackupRestore}
						aeroCluster.Spec.Image = testutil.GetEnterpriseImage(testutil.BackupRestoreServerVersion)
						aeroCluster.Spec.AerospikeAccessControl = backupRestoreUserAccessControl()
						aeroCluster.Spec.AerospikeAccessControl.Roles = []asdbv1.AerospikeRoleSpec{
							{Name: "abs-backup-restore", Privileges: []string{"backup-admin", "restore-admin"}},
						}

						Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

						current := &asdbv1.AerospikeCluster{}
						Expect(envtests.K8sClient.Get(ctx, clusterNamespacedName, current)).To(Succeed())

						current.Spec.PreviewFeatures = nil

						err := envtests.K8sClient.Update(ctx, current)
						Expect(err).To(HaveOccurred())

						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(testutil.WebhookErrorPrefix, "abs-backup-restore", "needs",
								asdbv1.PreviewFeatureBackupRestore).
							Validate(err)
					})

				It("allows a custom role named backup-admin when backup-restore preview is disabled", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl.Roles = []asdbv1.AerospikeRoleSpec{
						{Name: "backup-admin", Privileges: []string{"read.test"}},
					}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})
			})

			Context("negative", func() {
				It("fails on backup-admin role when backup-restore preview is disabled", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = backupRestoreUserAccessControl()

					expectDeployFailsACWebhook(ctx, aeroCluster, "non-existent role", "backup-admin",
						testutil.WebhookErrorPrefix)
				})

				It("fails on a custom role named restore-admin when backup-restore preview is enabled", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureBackupRestore}
					aeroCluster.Spec.Image = testutil.GetEnterpriseImage(testutil.BackupRestoreServerVersion)
					aeroCluster.Spec.AerospikeAccessControl.Roles = []asdbv1.AerospikeRoleSpec{
						{Name: "restore-admin", Privileges: []string{"read.test"}},
					}

					expectDeployFailsACWebhook(ctx, aeroCluster, "cannot create or modify predefined role",
						"restore-admin", testutil.WebhookErrorPrefix)
				})

				DescribeTable("fails on a backup-admin privilege in a custom role",
					func(previewFeatures []string, privilege string, msgSubs ...string) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.PreviewFeatures = previewFeatures
						aeroCluster.Spec.Image = testutil.GetEnterpriseImage(testutil.BackupRestoreServerVersion)
						aeroCluster.Spec.AerospikeAccessControl.Roles = []asdbv1.AerospikeRoleSpec{
							{Name: "abs-backup", Privileges: []string{privilege}},
						}

						expectDeployFailsACWebhook(ctx, aeroCluster, append(msgSubs, testutil.WebhookErrorPrefix)...)
					},
					Entry("when backup-restore preview is disabled", nil, "backup-admin",
						"backup-admin", "needs", asdbv1.PreviewFeatureBackupRestore),
					Entry("with a namespace scope", []string{asdbv1.PreviewFeatureBackupRestore}, "backup-admin.test",
						"backup-admin.test", "cannot have namespace or set scope"),
				)
			})
		})

		Context("spec.aerospikeAccessControl.adminPolicy", func() {
			Context("negative", func() {
				It("rejects negative adminPolicy timeout", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl.AdminPolicy = &asdbv1.AerospikeClientAdminPolicy{
						Timeout: -1,
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix,
							"Invalid value: -1:",
							"timeout in body should be greater than or equal to 0").
						Validate(err)
				})
			})
		})

		Context("spec.aerospikeConfig.security.default-password-file", func() {
			Context("negative", func() {
				It("fails if volume is not present for default-password-file", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 4)
					aeroCluster.Spec.RackConfig.Racks = []asdbv1.Rack{{ID: 1}, {ID: 2}}
					aeroCluster.Spec.RackConfig.Namespaces = []string{"test"}
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeySecurity] = map[string]interface{}{
						"default-password-file": "randompath",
					}

					expectDeployFailsACWebhook(ctx, aeroCluster,
						"feature-key-file paths or tls paths or default-password-file path or "+
							"xdr.dcs auth-password-file path are not mounted",
						"create an entry for 'randompath' in 'storage.volumes'",
						testutil.WebhookErrorPrefix)
				})

				It("fails if volume source is not secret for default-password-file", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 4)
					aeroCluster.Spec.RackConfig.Racks = []asdbv1.Rack{{ID: 1}, {ID: 2}}
					aeroCluster.Spec.RackConfig.Namespaces = []string{"test"}
					//nolint:gosec // G101 test path literal, not real credentials
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeySecurity] = map[string]interface{}{
						"default-password-file": "/etc/aerospike/defaultpass/password.conf",
					}
					aeroCluster.Spec.Storage.Volumes = append(aeroCluster.Spec.Storage.Volumes, asdbv1.VolumeSpec{
						Name: "defaultpass",
						Source: asdbv1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
						Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
							Path: "/etc/aerospike/defaultpass",
						},
					})

					expectDeployFailsACWebhook(ctx, aeroCluster,
						"default-password-file path /etc/aerospike/defaultpass/password.conf",
						"volume source should be secret in storage config, volume",
						testutil.WebhookErrorPrefix)
				})
			})
		})

		Context("spec.aerospikeConfig.network.tls", func() {
			Context("negative", func() {
				It("rejects Create when tls entry has cert-file without key-file", func() {
					aeroCluster := testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork] = networkTLSConfigCertOnlyForTest()

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(tlsCertKeyParityWebhookSubstrings...).
						Validate(err)
				})

				It("rejects Create when tls entry has key-file without cert-file", func() {
					aeroCluster := testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork] = networkTLSConfigKeyOnlyForTest()

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(tlsCertKeyParityWebhookSubstrings...).
						Validate(err)
				})

				It("rejects Create when first tls entry is valid and second has cert-file without key-file", func() {
					aeroCluster := testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork] = networkTLSConfigSecondTLSEntryCertOnlyForTest()

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(tlsCertKeyParityWebhookSubstrings...).
						Validate(err)
				})

				It("rejects Create when first tls entry is valid and second has key-file without cert-file", func() {
					aeroCluster := testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork] = networkTLSConfigSecondTLSEntryKeyOnlyForTest()

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(tlsCertKeyParityWebhookSubstrings...).
						Validate(err)
				})
			})

			Context("positive", func() {
				It("allows Create when first tls entry is valid and second has only ca-file", func() {
					aeroCluster := testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork] = networkTLSConfigSecondTLSEntryCAFileOnly()

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())
				})

				It("allows Create when first tls entry is valid and second has only ca-path", func() {
					aeroCluster := testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork] = networkTLSConfigSecondTLSEntryCAPathOnly()

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())
				})
			})
		})
	})

	Context("Update validation", func() {
		AfterEach(func() {
			deleteCluster(ctx, clusterNamespacedName)
		})

		Context("spec.aerospikeConfig.network.tls", func() {
			Context("negative", func() {
				DescribeTable("rejects Update when tls entry violates cert-file and key-file parity",
					func(invalidNetwork map[string]interface{}) {
						aeroCluster := testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
						Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

						toBreak, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
						Expect(err).ToNot(HaveOccurred())

						toBreak.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork] = invalidNetwork

						err = envtests.K8sClient.Update(ctx, toBreak)
						Expect(err).To(HaveOccurred())
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(tlsCertKeyParityWebhookSubstrings...).
							Validate(err)
					},
					Entry("cert-file without key-file", networkTLSConfigCertOnlyForTest()),
					Entry("key-file without cert-file", networkTLSConfigKeyOnlyForTest()),
				)
			})
		})

		Context("spec.aerospikeAccessControl (users)", func() {
			Context("negative", func() {
				It("rejects username longer than 63 characters on update (MaxLength=63)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeAccessControl = validAccessControlForDeployPositive()
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.AerospikeAccessControl.Users[1].Name = strings.Repeat("u", 64)
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "aerospikeAccessControl.users", "63").
						Validate(err)
				})

				It("fails when user authMode is changed from PKI to Internal", func() {
					aeroCluster := testCluster.CreatePKIAuthEnabledCluster(clusterNamespacedName, 2)
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current := &asdbv1.AerospikeCluster{}
					err = envtests.K8sClient.Get(ctx, types.NamespacedName{
						Name: clusterNamespacedName.Name, Namespace: clusterNamespacedName.Namespace}, current)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.AerospikeAccessControl.Users[0].AuthMode = asdbv1.AerospikeAuthModeInternal
					current.Spec.AerospikeAccessControl.Users[0].SecretName = test.AuthSecretName
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"user admin is not allowed to update authMode from PKI to Internal").
						Validate(err)
				})
			})
		})

		Context("spec.aerospikeConfig.service.enforce-fips", func() {
			const singleUpdateErr = "cannot set service.enforce-fips to true and change users to PKIOnly authMode " +
				"in a single update"

			setEnforceFIPS := func(aeroCluster *asdbv1.AerospikeCluster) {
				serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
				serviceConf[asdbv1.ConfKeyEnforceFIPS] = true
			}

			setAdminPKIOnly := func(aeroCluster *asdbv1.AerospikeCluster) {
				aeroCluster.Spec.AerospikeAccessControl.Users[0].AuthMode = asdbv1.AerospikeAuthModePKIOnly
				aeroCluster.Spec.AerospikeAccessControl.Users[0].SecretName = ""
			}

			// createInternalAdminCluster deploys a cluster whose admin uses Internal auth.
			// It has operatorClientCert, so its users can move to PKIOnly later.
			createInternalAdminCluster := func(image string) *asdbv1.AerospikeCluster {
				GinkgoHelper()

				aeroCluster := testCluster.CreatePKIAuthEnabledCluster(clusterNamespacedName, 2)
				aeroCluster.Spec.Image = image
				aeroCluster.Spec.AerospikeAccessControl.Users[0].AuthMode = asdbv1.AerospikeAuthModeInternal
				aeroCluster.Spec.AerospikeAccessControl.Users[0].SecretName = test.AuthSecretName
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

				current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
				Expect(err).ToNot(HaveOccurred())

				return current
			}

			expectUpdateError := func(aeroCluster *asdbv1.AerospikeCluster, msg string) {
				GinkgoHelper()

				err := envtests.K8sClient.Update(ctx, aeroCluster)
				Expect(err).To(HaveOccurred())

				envtests.NewStatusErrorMatcher().
					WithMessageSubstrings(testutil.WebhookErrorPrefix, msg).
					Validate(err)
			}

			It("fails when enforce-fips is added while a user is Internal", func() {
				current := createInternalAdminCluster(fipsTestImage)

				setEnforceFIPS(current)
				expectUpdateError(current, "authMode for all users must be PKIOnly when service.enforce-fips is true")
			})

			It("fails when enforce-fips is added with users switched to PKIOnly in the same update", func() {
				current := createInternalAdminCluster(fipsTestImage)

				setAdminPKIOnly(current)
				setEnforceFIPS(current)
				expectUpdateError(current, singleUpdateErr)
			})

			It("fails when the UBI image, enforce-fips and PKIOnly users are set in the same update", func() {
				current := createInternalAdminCluster(testutil.BaseEnterpriseImage + ":8.2.1.0")

				current.Spec.Image = fipsTestImage
				setAdminPKIOnly(current)
				setEnforceFIPS(current)
				expectUpdateError(current, singleUpdateErr)
			})

			It("fails when enforce-fips is added before the operator applies the PKIOnly users", func() {
				current := createInternalAdminCluster(fipsTestImage)

				// The operator has applied the Internal admin.
				current.Status.AerospikeAccessControl = current.Spec.AerospikeAccessControl.DeepCopy()
				Expect(envtests.K8sClient.Status().Update(ctx, current)).To(Succeed())

				setAdminPKIOnly(current)
				Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())

				setEnforceFIPS(current)
				expectUpdateError(current, singleUpdateErr)

				// The operator applies the PKIOnly admin and updates the status.
				current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
				Expect(err).ToNot(HaveOccurred())

				current.Status.AerospikeAccessControl = current.Spec.AerospikeAccessControl.DeepCopy()
				Expect(envtests.K8sClient.Status().Update(ctx, current)).To(Succeed())

				setEnforceFIPS(current)
				Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
			})

			It("allows PKIOnly users first, then the UBI image with enforce-fips", func() {
				current := createInternalAdminCluster(testutil.BaseEnterpriseImage + ":8.2.1.0")

				setAdminPKIOnly(current)
				Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())

				current.Spec.Image = fipsTestImage
				setEnforceFIPS(current)
				Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
			})
		})

		Context("spec.aerospikeAccessControl (validation)", func() {
			Context("negative", func() {
				It("fails when access control is updated while security is disabled", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current := &asdbv1.AerospikeCluster{}
					err = envtests.K8sClient.Get(ctx, types.NamespacedName{
						Name: clusterNamespacedName.Name, Namespace: clusterNamespacedName.Namespace}, current)
					Expect(err).ToNot(HaveOccurred())

					// Disable security and attempt to update aerospikeAccessControl.
					delete(current.Spec.AerospikeConfig.Value, asdbv1.ConfKeySecurity)
					current.Spec.AerospikeAccessControl.Users = append(
						current.Spec.AerospikeAccessControl.Users,
						asdbv1.AerospikeUserSpec{
							Name:       "u1",
							SecretName: test.AuthSecretName,
							Roles:      []string{"read"},
						},
					)

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"aerospikeAccessControl cannot be updated when security is disabled").
						Validate(err)
				})

				It("fails when aerospikeAccessControl is removed once set", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current := &asdbv1.AerospikeCluster{}
					err = envtests.K8sClient.Get(ctx, types.NamespacedName{
						Name: clusterNamespacedName.Name, Namespace: clusterNamespacedName.Namespace}, current)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.AerospikeAccessControl = nil
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"security is enabled but access control is missing").
						Validate(err)
				})

				It("fails when role quota params are set but security.enable-quotas is false", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeySecurity] = map[string]interface{}{
						"enable-quotas": true,
					}
					aeroCluster.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Roles: []asdbv1.AerospikeRoleSpec{
							{
								Name:       "profiler",
								Privileges: []string{"read-write.test", "read.test"},
								ReadQuota:  1,
								WriteQuota: 1,
							},
						},
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:       "admin",
								SecretName: test.AuthSecretName,
								Roles:      []string{"sys-admin", "user-admin"},
							},
							{
								Name:       "profileUser",
								SecretName: test.AuthSecretName,
								Roles:      []string{"profiler"},
							},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current := &asdbv1.AerospikeCluster{}
					err = envtests.K8sClient.Get(ctx, types.NamespacedName{
						Name: clusterNamespacedName.Name, Namespace: clusterNamespacedName.Namespace}, current)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.AerospikeConfig.Value[asdbv1.ConfKeySecurity] = map[string]interface{}{
						"enable-quotas": false,
					}
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"security.enable-quotas is set to false but quota params are").
						Validate(err)
				})

				It("fails when PKIOnly authMode is enabled while TLS rollout is in progress", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current := &asdbv1.AerospikeCluster{}
					err = envtests.K8sClient.Get(ctx, types.NamespacedName{
						Name: clusterNamespacedName.Name, Namespace: clusterNamespacedName.Namespace}, current)
					Expect(err).ToNot(HaveOccurred())

					// Step 1: enable TLS first (valid standalone update).
					current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork] = networkTLSConfigForTest()
					current.Spec.OperatorClientCertSpec = adminOperatorCertForTest()
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).ToNot(HaveOccurred())

					// Step 2: simulate rollout-in-progress by keeping status on non-TLS config.
					// This mirrors "spec has TLS while status does not" used by webhook validation.
					currentWithStatus := &asdbv1.AerospikeCluster{}
					err = envtests.K8sClient.Get(ctx, types.NamespacedName{
						Name: clusterNamespacedName.Name, Namespace: clusterNamespacedName.Namespace}, currentWithStatus)
					Expect(err).ToNot(HaveOccurred())

					currentWithStatus.Status.AerospikeConfig = &asdbv1.AerospikeConfigSpec{
						Value: map[string]interface{}{
							asdbv1.ConfKeyNetwork: map[string]interface{}{
								asdbv1.ConfKeyNetworkService: map[string]interface{}{
									asdbv1.ConfKeyPort: 3000,
								},
							},
						},
					}
					err = envtests.K8sClient.Status().Update(ctx, currentWithStatus)
					Expect(err).ToNot(HaveOccurred())

					// Step 3: now enable PKIOnly while TLS rollout is still in progress.
					toUpdate := &asdbv1.AerospikeCluster{}
					err = envtests.K8sClient.Get(ctx, types.NamespacedName{
						Name: clusterNamespacedName.Name, Namespace: clusterNamespacedName.Namespace}, toUpdate)
					Expect(err).ToNot(HaveOccurred())

					toUpdate.Spec.AerospikeAccessControl.Users[0].AuthMode = asdbv1.AerospikeAuthModePKIOnly
					toUpdate.Spec.AerospikeAccessControl.Users[0].SecretName = ""

					err = envtests.K8sClient.Update(ctx, toUpdate)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"cannot enable PKIOnly authMode while TLS rollout is in progress").
						Validate(err)
				})

				It("fails when TLS and PKIOnly are enabled in a single update", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current := &asdbv1.AerospikeCluster{}
					err = envtests.K8sClient.Get(ctx, types.NamespacedName{
						Name: clusterNamespacedName.Name, Namespace: clusterNamespacedName.Namespace}, current)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork] = networkTLSConfigForTest()
					current.Spec.OperatorClientCertSpec = adminOperatorCertForTest()
					current.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
						Users: []asdbv1.AerospikeUserSpec{
							{
								Name:     "admin",
								AuthMode: asdbv1.AerospikeAuthModePKIOnly,
								Roles:    []string{"sys-admin", "user-admin"},
							},
						},
					}
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"cannot enable TLS and PKIOnly authMode in a single update").
						Validate(err)
				})
			})
		})

		Context("spec.aerospikeAccessControl (roles)", func() {
			BeforeEach(func() {
				aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
				aeroCluster.Spec.AerospikeAccessControl = validAccessControlForDeployPositive()
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
			})

			Context("negative", func() {
				DescribeTable("rejects invalid role name on update",
					func(invalidRoleName string, msgSubs ...string) {
						current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
						Expect(err).ToNot(HaveOccurred())

						current.Spec.AerospikeAccessControl.Roles[0].Name = invalidRoleName
						err = envtests.K8sClient.Update(ctx, current)
						Expect(err).To(HaveOccurred())
						envtests.NewStatusErrorMatcher().WithMessageSubstrings(msgSubs...).Validate(err)
					},
					Entry("empty string (MinLength=1)", "",
						testutil.CRDSchemaErrorPrefix, "name in body should be at least 1 chars long"),
					Entry("exceeds max length (MaxLength=63)", strings.Repeat("a", 64),
						testutil.CRDSchemaErrorPrefix, "aerospikeAccessControl.roles", "63"),
				)
			})
		})
	})
})
