package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/controller/storage"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
	"github.com/openshift/vcf-migration-operator/internal/util"
)

// Names of the storage objects that planningFixture seeds in its fake KubeClient.
const (
	planningFixtureNamespace = "app"
	planningFixturePVCName   = "data"
	planningFixturePVName    = "pv"
)

var _ = Describe("Storage planning against the API server", func() {
	// The migration and StorageWorkloadMigration live in envtest so status
	// subresources, generations, and CEL rules are enforced by a real API
	// server. PVs and PVCs stay in planningFixture's fake KubeClient.
	Context("with storage migration enabled", func() {
		var (
			controllerReconciler *VmwareCloudFoundationMigrationReconciler
			vcfClusterObject     *migrationv1alpha1.VmwareCloudFoundationMigration
		)

		BeforeEach(func() {
			controllerReconciler, vcfClusterObject = planningFixture(GinkgoT(), func(r *VmwareCloudFoundationMigrationReconciler, _ *migrationv1alpha1.VmwareCloudFoundationMigration) {
				r.Client = k8sClient
			})
			vcfClusterObject.Spec.State = migrationv1alpha1.MigrationStateRunning
			createMigration(vcfClusterObject)
		})

		It("requires Planning when starting directly in Running", func() {
			_, err := reconcileAndRefresh(controllerReconciler, vcfClusterObject)
			Expect(err).NotTo(HaveOccurred())
			Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionReady)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", migrationv1alpha1.ReasonPlanningRequired),
			))
			expectNoStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionInfrastructurePrepared)
			expectNoStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionStoragePlanned)
			Expect(vcfClusterObject.Status.StartTime).To(BeNil())
		})

		Context("after switching to Planning with preflight validated", func() {
			var planKey client.ObjectKey

			BeforeEach(func() {
				vcfClusterObject.Spec.State = migrationv1alpha1.MigrationStatePlanning
				Expect(k8sClient.Update(ctx, vcfClusterObject)).To(Succeed())
				markInfrastructurePrepared(vcfClusterObject)

				namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: planningFixtureNamespace}}
				Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, namespace))).To(Succeed())
				planKey = client.ObjectKey{Namespace: planningFixtureNamespace, Name: storage.PlanName(vcfClusterObject)}
				DeferCleanup(func() {
					plan := &migrationv1alpha1.StorageWorkloadMigration{
						ObjectMeta: metav1.ObjectMeta{Namespace: planKey.Namespace, Name: planKey.Name},
					}
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, plan))).To(Succeed())
				})
			})

			It("persists the storage plan and waits for Running without starting the migration", func() {
				result, err := reconcileAndRefresh(controllerReconciler, vcfClusterObject)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(storage.PlanningResync))
				Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionStoragePlanned)).To(HaveField("Reason", migrationv1alpha1.ReasonCompleted))
				Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionReady)).To(HaveField("Reason", migrationv1alpha1.ReasonWaitingOnRunningAfterPlanning))
				expectNoStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionDestinationInitialized)
				Expect(vcfClusterObject.Status.StartTime).To(BeNil())

				plan := getStorageWorkloadMigration(planKey)
				Expect(plan.Status.Phase).To(Equal(migrationv1alpha1.StorageWorkloadMigrationPhasePlanning))
				Expect(plan.Status.Volumes).To(HaveLen(1))
				Expect(plan.Status.Volumes[0].DataMigrationMethod).To(Equal(migrationv1alpha1.StorageDataMigrationMethodRsync))
				Expect(plan.Status.Volumes[0].Target).NotTo(BeNil())
				Expect(plan.Status.Volumes[0].Target.StorageClass).To(HaveField("Name", "thin-csi"))

			})

			It("requires successful storage planning before entering Running", func() {
				setPVCTargetFailureDomain(controllerReconciler, "missing")
				_, err := reconcileAndRefresh(controllerReconciler, vcfClusterObject)
				Expect(err).NotTo(HaveOccurred())
				Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionStoragePlanned)).To(HaveField("Status", metav1.ConditionFalse))

				vcfClusterObject.Spec.State = migrationv1alpha1.MigrationStateRunning
				Expect(k8sClient.Update(ctx, vcfClusterObject)).To(Succeed())
				_, err = reconcileAndRefresh(controllerReconciler, vcfClusterObject)
				Expect(err).NotTo(HaveOccurred())
				Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionReady)).To(HaveField("Reason", migrationv1alpha1.ReasonPlanningRequired))
				Expect(vcfClusterObject.Status.StartTime).To(BeNil())
			})

			Context("after a successful planning pass", func() {
				BeforeEach(func() {
					_, err := reconcileAndRefresh(controllerReconciler, vcfClusterObject)
					Expect(err).NotTo(HaveOccurred())
					Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionStoragePlanned)).To(SatisfyAll(
						HaveField("Status", metav1.ConditionTrue),
						HaveField("ObservedGeneration", vcfClusterObject.Generation),
					))
				})

				It("persists and clears a blocker as the PVC target failure domain changes", func() {
					setPVCTargetFailureDomain(controllerReconciler, "missing")
					_, err := reconcileAndRefresh(controllerReconciler, vcfClusterObject)
					Expect(err).NotTo(HaveOccurred())
					Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionStoragePlanned)).To(HaveField("Status", metav1.ConditionFalse))
					plan := getStorageWorkloadMigration(planKey)
					Expect(plan.Status.Volumes).To(HaveLen(1))
					Expect(plan.Status.Volumes[0].Blockers).To(ContainElement(HaveField("Reason", "TargetFailureDomainInvalid")))

					setPVCTargetFailureDomain(controllerReconciler, vcfClusterObject.Spec.FailureDomains[0].Name)
					_, err = reconcileAndRefresh(controllerReconciler, vcfClusterObject)
					Expect(err).NotTo(HaveOccurred())
					Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionStoragePlanned)).To(HaveField("Status", metav1.ConditionTrue))
					plan = getStorageWorkloadMigration(planKey)
					Expect(plan.Status.Volumes).To(HaveLen(1))
					Expect(plan.Status.Volumes[0].Blockers).To(BeEmpty())
				})

				Context("when switching back to Running", func() {
					BeforeEach(func() {
						oldGeneration := vcfClusterObject.Generation
						vcfClusterObject.Spec.State = migrationv1alpha1.MigrationStateRunning
						Expect(k8sClient.Update(ctx, vcfClusterObject)).To(Succeed())
						Expect(vcfClusterObject.Generation).To(BeNumerically(">", oldGeneration))
					})

					It("revalidates infrastructure for the new generation before starting", func() {
						_, err := reconcileAndRefresh(controllerReconciler, vcfClusterObject)
						Expect(err).To(MatchError(ContainSubstring("target credentials secret")))
						Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionInfrastructurePrepared)).To(SatisfyAll(
							HaveField("Status", metav1.ConditionFalse),
							HaveField("ObservedGeneration", vcfClusterObject.Generation),
						))
						Expect(vcfClusterObject.Status.StartTime).To(BeNil())
					})

					It("replans storage before starting even when infrastructure has revalidated", func() {
						markInfrastructurePrepared(vcfClusterObject)
						pvs := controllerReconciler.KubeClient.CoreV1().PersistentVolumes()
						pv, err := pvs.Get(ctx, planningFixturePVName, metav1.GetOptions{})
						Expect(err).NotTo(HaveOccurred())
						pv.Spec.VolumeMode = ptr.To(corev1.PersistentVolumeBlock)
						_, err = pvs.Update(ctx, pv, metav1.UpdateOptions{})
						Expect(err).NotTo(HaveOccurred())

						_, err = reconcileAndRefresh(controllerReconciler, vcfClusterObject)
						Expect(err).NotTo(HaveOccurred())
						Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionStoragePlanned)).To(SatisfyAll(
							HaveField("Status", metav1.ConditionFalse),
							HaveField("ObservedGeneration", vcfClusterObject.Generation),
						))
						Expect(vcfClusterObject.Status.StartTime).To(BeNil())
					})

					It("records the workflow and stops before infrastructure changes without rewriting unchanged SWMs", func() {
						markInfrastructurePrepared(vcfClusterObject)
						planVersion := getStorageWorkloadMigration(planKey).ResourceVersion

						_, err := reconcileAndRefresh(controllerReconciler, vcfClusterObject)
						Expect(err).NotTo(HaveOccurred())
						Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionStoragePlanned)).To(HaveField("Reason", migrationv1alpha1.ReasonCompleted))
						Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionReady)).To(HaveField("Reason", migrationv1alpha1.ReasonProgressing))
						Expect(apimeta.FindStatusCondition(vcfClusterObject.Status.Conditions, migrationv1alpha1.ConditionDestinationInitialized)).To(BeNil())
						Expect(vcfClusterObject.Status.StartTime).NotTo(BeNil())
						Expect(vcfClusterObject.Status.StorageMigrationSelected).To(BeTrue())
						Expect(getStorageWorkloadMigration(planKey).ResourceVersion).To(Equal(planVersion))
					})

					It("updates the existing SWM when a source PVC is replaced", func() {
						markInfrastructurePrepared(vcfClusterObject)
						pvcs := controllerReconciler.KubeClient.CoreV1().PersistentVolumeClaims(planningFixtureNamespace)
						pvs := controllerReconciler.KubeClient.CoreV1().PersistentVolumes()
						setClaimUID := func(uid string) {
							pvc, err := pvcs.Get(ctx, planningFixturePVCName, metav1.GetOptions{})
							Expect(err).NotTo(HaveOccurred())
							pv, err := pvs.Get(ctx, planningFixturePVName, metav1.GetOptions{})
							Expect(err).NotTo(HaveOccurred())
							pvc.UID = types.UID(uid)
							pv.Spec.ClaimRef.UID = types.UID(uid)
							_, err = pvcs.Update(ctx, pvc, metav1.UpdateOptions{})
							Expect(err).NotTo(HaveOccurred())
							_, err = pvs.Update(ctx, pv, metav1.UpdateOptions{})
							Expect(err).NotTo(HaveOccurred())
						}
						setClaimUID("replacement-pvc-uid")

						_, err := reconcileAndRefresh(controllerReconciler, vcfClusterObject)
						Expect(err).NotTo(HaveOccurred())
						Expect(expectStatusCondition(vcfClusterObject, migrationv1alpha1.ConditionReady)).To(HaveField("Reason", migrationv1alpha1.ReasonProgressing))
						Expect(getStorageWorkloadMigration(planKey).Status.Volumes).To(ConsistOf(
							HaveField("SourcePVC.UID", types.UID("replacement-pvc-uid")),
						))
						Expect(vcfClusterObject.Status.StartTime).NotTo(BeNil())
						Expect(vcfClusterObject.Status.StorageMigrationSelected).To(BeTrue())
					})
				})
			})
		})
	})

	Context("spec.storage validation", func() {
		It("allows editing storage in Pending and in Planning before start", func() {
			_, m := planningFixture(GinkgoT())
			m.Spec.State = migrationv1alpha1.MigrationStatePending
			m.Spec.Storage = nil
			createMigration(m)

			m.Spec.Storage = &migrationv1alpha1.StorageMigrationSpec{DataMigrationStrategy: migrationv1alpha1.VolumeDataMigrationStrategyRsync}
			Expect(k8sClient.Update(ctx, m)).To(Succeed())

			m.Spec.State = migrationv1alpha1.MigrationStatePlanning
			m.Spec.Storage.DataMigrationStrategy = migrationv1alpha1.VolumeDataMigrationStrategyAuto
			Expect(k8sClient.Update(ctx, m)).To(Succeed())

			m.Spec.Storage = nil
			Expect(k8sClient.Update(ctx, m)).To(Succeed())
		})

		Context("outside the editable states", func() {
			var (
				running  = migrationv1alpha1.MigrationStateRunning
				planning = migrationv1alpha1.MigrationStatePlanning
				paused   = migrationv1alpha1.MigrationStatePaused
				auto     = &migrationv1alpha1.StorageMigrationSpec{DataMigrationStrategy: migrationv1alpha1.VolumeDataMigrationStrategyAuto}
				rsync    = &migrationv1alpha1.StorageMigrationSpec{DataMigrationStrategy: migrationv1alpha1.VolumeDataMigrationStrategyRsync}
				mapped   = &migrationv1alpha1.StorageMigrationSpec{
					DataMigrationStrategy: migrationv1alpha1.VolumeDataMigrationStrategyAuto,
					StorageClassMapping:   []migrationv1alpha1.StorageClassMapping{{Source: "thin-csi", Target: "target-csi"}},
				}
			)

			DescribeTable("rejects storage changes",
				func(oldState, newState migrationv1alpha1.MigrationState, oldStorage, newStorage *migrationv1alpha1.StorageMigrationSpec) {
					_, m := planningFixture(GinkgoT())
					m.Spec.State = oldState
					m.Spec.Storage = oldStorage.DeepCopy()
					createMigration(m)

					m.Spec.State = newState
					m.Spec.Storage = newStorage.DeepCopy()
					expectStorageUpdateRejected(m)
				},
				Entry("while switching to Running", planning, running, auto, rsync),
				Entry("while switching back to Planning", running, planning, auto, rsync),
				Entry("while switching to Paused", running, paused, auto, rsync),
				Entry("while remaining Paused", paused, paused, auto, rsync),
				Entry("when adding storage in Running", running, running, nil, auto),
				Entry("when removing storage in Running", running, running, auto, nil),
				Entry("when changing the storage class mapping in Running", running, running, auto, mapped),
			)
		})

		It("allows edits after returning to Planning in a separate update before start", func() {
			_, m := planningFixture(GinkgoT())
			m.Spec.State = migrationv1alpha1.MigrationStateRunning
			createMigration(m)

			m.Spec.State = migrationv1alpha1.MigrationStatePlanning
			Expect(k8sClient.Update(ctx, m)).To(Succeed())

			m.Spec.Storage.DataMigrationStrategy = migrationv1alpha1.VolumeDataMigrationStrategyRsync
			Expect(k8sClient.Update(ctx, m)).To(Succeed())
		})

		It("does not unlock storage by returning to Planning after start", func() {
			_, m := planningFixture(GinkgoT())
			m.Spec.State = migrationv1alpha1.MigrationStateRunning
			createMigration(m)
			now := metav1.Now()
			m.Status.StartTime = &now
			Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())

			m.Spec.State = migrationv1alpha1.MigrationStatePlanning
			Expect(k8sClient.Update(ctx, m)).To(Succeed())

			m.Spec.Storage.DataMigrationStrategy = migrationv1alpha1.VolumeDataMigrationStrategyRsync
			expectStorageUpdateRejected(m)
		})
	})

	It("rejects enabling migrateStorage after the migration has started", func() {
		_, m := planningFixture(GinkgoT())
		m.Spec.MigrateStorage = false
		m.Spec.Storage = nil
		createMigration(m)

		By("toggling migrateStorage freely before the migration starts")
		m.Spec.MigrateStorage = true
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
		m.Spec.MigrateStorage = false
		Expect(k8sClient.Update(ctx, m)).To(Succeed())

		By("recording the migration start time")
		now := metav1.Now()
		m.Status.StartTime = &now
		Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())

		By("rejecting migrateStorage=true once the migration has started")
		m.Spec.MigrateStorage = true
		err := k8sClient.Update(ctx, m)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "Update error: %v", err)
		Expect(err).To(MatchError(ContainSubstring("migrateStorage cannot be enabled after the migration has started")))
	})
})

func expectStorageUpdateRejected(m *migrationv1alpha1.VmwareCloudFoundationMigration) {
	GinkgoHelper()
	err := k8sClient.Update(ctx, m)
	Expect(apierrors.IsInvalid(err)).To(BeTrue(), "Update error: %v", err)
	Expect(err).To(MatchError(ContainSubstring("spec.storage: Invalid value:")))
	Expect(err).To(MatchError(ContainSubstring("storage can only be changed before migration starts")))
}

func markInfrastructurePrepared(m *migrationv1alpha1.VmwareCloudFoundationMigration) {
	GinkgoHelper()
	util.SetCondition(m, migrationv1alpha1.ConditionInfrastructurePrepared, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "preflight validated")
	Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())
}

func getStorageWorkloadMigration(key client.ObjectKey) *migrationv1alpha1.StorageWorkloadMigration {
	GinkgoHelper()
	plan := &migrationv1alpha1.StorageWorkloadMigration{}
	Expect(k8sClient.Get(ctx, key, plan)).To(Succeed())
	return plan
}

// createMigration creates a planningFixture migration in envtest and deletes it
// after the spec. Server-populated metadata and status are cleared first
// because the API server rejects or overwrites them on create.
func createMigration(m *migrationv1alpha1.VmwareCloudFoundationMigration) {
	GinkgoHelper()
	m.UID = ""
	m.ResourceVersion = ""
	m.Generation = 0
	m.Status = migrationv1alpha1.VmwareCloudFoundationMigrationStatus{}
	Expect(k8sClient.Create(ctx, m)).To(Succeed())
	DeferCleanup(func() {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(m), m)).To(Succeed())
		Expect(k8sClient.Delete(ctx, m)).To(Succeed())
		releaseMigrationFinalizer(ctx, m)
	})
}

// reconcileAndRefresh runs one reconcile for m and reloads m from the API
// server, so callers can assert on the persisted status even when the
// reconcile fails.
func reconcileAndRefresh(r *VmwareCloudFoundationMigrationReconciler, m *migrationv1alpha1.VmwareCloudFoundationMigration) (ctrl.Result, error) {
	GinkgoHelper()
	key := client.ObjectKeyFromObject(m)
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	Expect(k8sClient.Get(ctx, key, m)).To(Succeed())
	return result, err
}

// expectStatusCondition fails the spec when m has no condition of the given
// type and otherwise returns it.
func expectStatusCondition(m *migrationv1alpha1.VmwareCloudFoundationMigration, conditionType string) metav1.Condition {
	GinkgoHelper()
	condition := apimeta.FindStatusCondition(m.Status.Conditions, conditionType)
	Expect(condition).NotTo(BeNil(), "condition %s not found in %+v", conditionType, m.Status.Conditions)
	return *condition
}

// expectNoStatusCondition fails the spec when m has a condition of the given type.
func expectNoStatusCondition(m *migrationv1alpha1.VmwareCloudFoundationMigration, conditionType string) {
	GinkgoHelper()
	Expect(apimeta.FindStatusCondition(m.Status.Conditions, conditionType)).To(BeNil(), "unexpected condition %s", conditionType)
}

// setPVCTargetFailureDomain sets the target failure domain override on the
// planningFixture PVC.
func setPVCTargetFailureDomain(r *VmwareCloudFoundationMigrationReconciler, failureDomain string) {
	GinkgoHelper()
	pvcs := r.KubeClient.CoreV1().PersistentVolumeClaims(planningFixtureNamespace)
	pvc, err := pvcs.Get(ctx, planningFixturePVCName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	pvc.Annotations = map[string]string{storageplan.TargetFailureDomainAnnotation: failureDomain}
	_, err = pvcs.Update(ctx, pvc, metav1.UpdateOptions{})
	Expect(err).NotTo(HaveOccurred())
}
