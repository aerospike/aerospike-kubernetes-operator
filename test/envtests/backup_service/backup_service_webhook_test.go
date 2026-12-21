package backupservice

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	asdbv1beta1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1beta1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/envtests"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/fixtures/backupconfig"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/testutil"
)

var _ = Describe("AerospikeBackupService validation", func() {
	ctx := context.TODO()

	var absNsNm types.NamespacedName

	BeforeEach(func() {
		// aerospike backup service namespace name
		absNsNm = uniqueNamespacedName("backup-service")
	})

	AfterEach(func() {
		deleteBackupService(ctx, absNsNm)
	})

	Context("Deploy validation", func() {
		// The listener rules themselves are covered by the GetListeners unit tests; these check the webhook wiring
		// and the checks that exist only in the webhook or the CRD schema.
		Context("spec.operatorClientCert", func() {
			Context("positive", func() {
				It("accepts HTTPS only with operatorClientCert", func() {
					Expect(envtests.K8sClient.Create(ctx,
						backupServiceWithHTTPS(absNsNm, operatorCertSpec()))).To(Succeed())
				})
			})

			Context("negative", func() {
				DescribeTable("rejects a backup service the operator cannot connect to",
					func(mutate func(*asdbv1beta1.AerospikeBackupService), errPrefix, errSubstr string) {
						backupService := backupServiceWithHTTPS(absNsNm, operatorCertSpec())
						mutate(backupService)

						err := envtests.K8sClient.Create(ctx, backupService)
						Expect(err).To(HaveOccurred())
						envtests.NewStatusErrorMatcher().WithMessageSubstrings(errPrefix, errSubstr).Validate(err)
					},
					Entry("operatorClientCert without service.https",
						func(b *asdbv1beta1.AerospikeBackupService) {
							b.Spec.Config = buildBackupServiceCR(absNsNm).Spec.Config
						},
						testutil.BackupServiceWebhookErrorPrefix, "service.https is not enabled"),
					Entry("client cert without a client key",
						func(b *asdbv1beta1.AerospikeBackupService) {
							b.Spec.OperatorClientCert.SecretCertSource.ClientCertFilename = "tls.crt"
						},
						testutil.BackupServiceWebhookErrorPrefix, "must be set together"),
					Entry("empty secretName (MinLength=1)",
						func(b *asdbv1beta1.AerospikeBackupService) {
							b.Spec.OperatorClientCert.SecretCertSource.SecretName = ""
						},
						testutil.BackupServiceCRDSchemaErrorPrefix, "secretName"),
					Entry("service.https on a backup service older than 3.7.0",
						func(b *asdbv1beta1.AerospikeBackupService) {
							b.Spec.Image = "aerospike/aerospike-backup-service:3.6.2"
						},
						testutil.BackupServiceWebhookErrorPrefix, "needs backup service 3.7.0 or later, image has 3.6.2"),
					Entry("disabled service.https on a backup service older than 3.7.0",
						func(b *asdbv1beta1.AerospikeBackupService) {
							config := backupconfig.BackupServiceBaseConfig()
							config[asdbv1beta1.ServiceKey] = map[string]interface{}{
								"https": map[string]interface{}{"disabled": true},
							}
							b.Spec.Config = runtime.RawExtension{Raw: backupconfig.MustMarshalConfig(config)}
							b.Spec.OperatorClientCert = nil
							b.Spec.Image = "aerospike/aerospike-backup-service:3.6.2"
						},
						testutil.BackupServiceWebhookErrorPrefix, "needs backup service 3.7.0 or later, image has 3.6.2"),
					Entry("HTTPS file not in a mounted Secret",
						func(b *asdbv1beta1.AerospikeBackupService) { b.Spec.SecretMounts = nil },
						testutil.BackupServiceWebhookErrorPrefix,
						"service.https.cert-file /etc/abs-tls/tls.crt is not in a mounted Secret"),
				)
			})
		})

		Context("service.backup.backup-mode", func() {
			Context("positive", func() {
				It("accepts backup-mode server", func() {
					Expect(envtests.K8sClient.Create(ctx, backupServiceWithServerMode(absNsNm))).To(Succeed())
				})
			})

			Context("negative", func() {
				DescribeTable("rejects a server-mode backup service that cannot run",
					func(mutate func(*asdbv1beta1.AerospikeBackupService), errSubstrs ...string) {
						backupService := backupServiceWithServerMode(absNsNm)
						mutate(backupService)

						err := envtests.K8sClient.Create(ctx, backupService)
						Expect(err).To(HaveOccurred())
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(append([]string{testutil.BackupServiceWebhookErrorPrefix},
								errSubstrs...)...).
							Validate(err)
					},
					Entry("backup service older than the first one with backup-mode",
						func(b *asdbv1beta1.AerospikeBackupService) {
							b.Spec.Image = backupconfig.BackupServiceImage
						},
						"service.backup.backup-mode needs backup service", "image has 3.7.0"),
					Entry("backup policy option of the scan mode",
						func(b *asdbv1beta1.AerospikeBackupService) {
							config := backupconfig.BackupServiceServerModeConfig()
							config[asdbv1beta1.BackupPoliciesKey] = map[string]interface{}{
								backupconfig.DefaultBackupPolicy: map[string]interface{}{"compact": true},
							}
							b.Spec.Config = runtime.RawExtension{Raw: backupconfig.MustMarshalConfig(config)}
						},
						`backup-mode "server" does not support`, "compact"),
				)
			})
		})
	})

	Context("Update validation", func() {
		Context("spec.config merged with the ConfigMap", func() {
			// The ConfigMap holds a routine, added by an AerospikeBackup, that uses the default backup policy.
			BeforeEach(func() {
				Expect(backupconfig.CreateStubBackupService(ctx, envtests.K8sClient, absNsNm,
					backupconfig.DefaultRestoreMergedConfig())).To(Succeed())
				DeferCleanup(backupconfig.DeleteStubBackupService, ctx, envtests.K8sClient, absNsNm)
			})

			// updateBackupPolicies replaces the backup policies in the AerospikeBackupService spec.
			updateBackupPolicies := func(policies map[string]interface{}) error {
				var backupService asdbv1beta1.AerospikeBackupService
				Expect(envtests.K8sClient.Get(ctx, absNsNm, &backupService)).To(Succeed())

				config := backupconfig.BackupServiceBaseConfig()
				config[asdbv1beta1.BackupPoliciesKey] = policies
				backupService.Spec.Config = runtime.RawExtension{Raw: backupconfig.MustMarshalConfig(config)}

				return envtests.K8sClient.Update(ctx, &backupService)
			}

			Context("negative", func() {
				It("rejects removing a backup policy that a backup routine uses", func() {
					err := updateBackupPolicies(map[string]interface{}{
						"other-policy": map[string]interface{}{"parallel": 3},
					})
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.BackupServiceWebhookErrorPrefix,
							"aerospike backup config is not valid "+absNsNm.String(),
							"test-routine", fmt.Sprintf("%q", backupconfig.DefaultBackupPolicy)).
						Validate(err)
				})

				It("rejects an invalid backup policy", func() {
					err := updateBackupPolicies(map[string]interface{}{
						backupconfig.DefaultBackupPolicy: map[string]interface{}{
							"compression": map[string]interface{}{"level": 3},
						},
					})
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.BackupServiceWebhookErrorPrefix, "compression").
						Validate(err)
				})
			})

			Context("positive", func() {
				It("accepts adding a backup policy while the routine's policy stays", func() {
					Expect(updateBackupPolicies(map[string]interface{}{
						backupconfig.DefaultBackupPolicy: map[string]interface{}{"parallel": 3},
						"other-policy":                   map[string]interface{}{"parallel": 2},
					})).To(Succeed())
				})
			})
		})
	})

	Context("Status validation", func() {
		Context("status.phase", func() {
			Context("negative", func() {
				It("rejects invalid phase value (Enum)", func() {
					backupService := buildBackupServiceCR(absNsNm)
					Expect(envtests.K8sClient.Create(ctx, backupService)).To(Succeed())

					backupService.Status.Phase = asdbv1beta1.AerospikeBackupServicePhase("InvalidPhase")
					err := envtests.K8sClient.Status().Update(ctx, backupService)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.BackupServiceCRDSchemaErrorPrefix, "phase",
							"Unsupported value").
						Validate(err)
				})
			})

			Context("positive", func() {
				It("accepts valid phase values (Enum)", func() {
					backupService := buildBackupServiceCR(absNsNm)
					Expect(envtests.K8sClient.Create(ctx, backupService)).To(Succeed())

					for _, phase := range []asdbv1beta1.AerospikeBackupServicePhase{
						asdbv1beta1.AerospikeBackupServiceInProgress,
						asdbv1beta1.AerospikeBackupServiceCompleted,
						asdbv1beta1.AerospikeBackupServiceError,
					} {
						backupService.Status.Phase = phase
						Expect(envtests.K8sClient.Status().Update(ctx, backupService)).To(Succeed())
					}
				})
			})
		})

		Context("status.scheme", func() {
			Context("negative", func() {
				It("rejects invalid scheme value (Enum)", func() {
					backupService := buildBackupServiceCR(absNsNm)
					Expect(envtests.K8sClient.Create(ctx, backupService)).To(Succeed())

					backupService.Status.Phase = asdbv1beta1.AerospikeBackupServiceCompleted
					backupService.Status.Scheme = corev1.URIScheme("FTP")
					err := envtests.K8sClient.Status().Update(ctx, backupService)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.BackupServiceCRDSchemaErrorPrefix, "scheme", "Unsupported value").
						Validate(err)
				})
			})
		})
	})
})
