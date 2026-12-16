package storage

import (
	"context"

	configv1 "github.com/openshift/api/config/v1"
	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	configclient "github.com/openshift/client-go/config/clientset/versioned"
	machineclient "github.com/openshift/client-go/machine/clientset/versioned"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
	"github.com/openshift/vcf-migration-operator/internal/util"
)

// Controller defines the interface boundary between the main migration
// reconciler and storage migration orchestration.
type Controller interface {
	// ForMigration binds storage operations to the migration for one reconcile.
	ForMigration(migration *migrationv1alpha1.VmwareCloudFoundationMigration) MigrationController

	// CheckStorageManagement validates vSphere CSI driver and Storage operator
	// management states during preflight. It returns a non-fatal warning when
	// applicable.
	CheckStorageManagement(ctx context.Context, migrateStorage bool) (string, error)

	// SetupWatches registers storage-specific watches on the controller builder.
	SetupWatches(bldr *builder.Builder) *builder.Builder
}

// MigrationController handles storage operations for one reconcile.
type MigrationController interface {
	// EnsureStoragePlanned computes and persists per-namespace storage plans
	// (StorageWorkloadMigration resources) and updates ConditionStoragePlanned.
	EnsureStoragePlanned(ctx context.Context) (ctrl.Result, error)

	// CheckSourceTopology verifies that CSI can resolve the source inventory's
	// topology before applying the two-vCenter configuration.
	CheckSourceTopology(ctx context.Context, infra *configv1.Infrastructure) error

	// DeleteStaleStoragePlans deletes planning records not covered by plan.
	// A nil plan removes all planning records owned by this migration or its predecessors.
	DeleteStaleStoragePlans(ctx context.Context, plan *storageplan.Plan) error

	// BlockUnsupportedStorageMigration guards the execution boundary until storage
	// migration execution is implemented, reporting whether execution was blocked.
	BlockUnsupportedStorageMigration() bool

	// ShouldRefreshPlan reports whether storage planning should re-run because
	// inventory may have changed.
	ShouldRefreshPlan() bool

	// EnsureWorkerSites labels source workers and verifies the target scheduling fence.
	EnsureWorkerSites(ctx context.Context, sourceServer string) (bool, error)

	// FencedWorkerTemplate prepares the MachineSet template used to create target
	// workers with the registration taint already in place.
	FencedWorkerTemplate(ctx context.Context, source *machinev1beta1.MachineSet) (*machinev1beta1.MachineSet, error)
}

// StorageController manages storage migration planning and workload migration
// plan lifecycle independently from the main migration reconciler.
type StorageController struct {
	Client client.Client
	// APIReader bypasses the cache for conflict retries and permission-checked reads.
	APIReader     client.Reader
	KubeClient    kubernetes.Interface
	ConfigClient  configclient.Interface
	MachineClient machineclient.Interface
	DynamicClient dynamic.Interface
	Recorder      events.EventRecorder
	// TargetReader reads target datastores and storage policies for planning.
	// When nil, each pass connects to the target vCenters in the migration spec.
	TargetReader TargetReader
	// SourceTopologyCheck overrides the live check of source topology using the
	// vSphere CSI identity when supplied.
	SourceTopologyCheck func(context.Context, []configv1.VSpherePlatformFailureDomainSpec) error

	migration *migrationv1alpha1.VmwareCloudFoundationMigration
}

var _ Controller = (*StorageController)(nil)

// NewStorageController creates a new StorageController with the given clients.
func NewStorageController(
	c client.Client,
	apiReader client.Reader,
	kubeClient kubernetes.Interface,
	configClient configclient.Interface,
	machineClient machineclient.Interface,
	dynamicClient dynamic.Interface,
	recorder events.EventRecorder,
) *StorageController {
	return &StorageController{
		Client:        c,
		APIReader:     apiReader,
		KubeClient:    kubeClient,
		ConfigClient:  configClient,
		MachineClient: machineClient,
		DynamicClient: dynamicClient,
		Recorder:      recorder,
	}
}

// ForMigration returns a copy of the controller bound to the reconcile's
// migration object. Storage status changes are visible to the caller, while
// the shared controller used by watches holds no reconcile state.
func (s *StorageController) ForMigration(migration *migrationv1alpha1.VmwareCloudFoundationMigration) MigrationController {
	scoped := *s
	scoped.migration = migration
	return &scoped
}

// SetupWatches registers storage-specific watches on the controller builder.
func (s *StorageController) SetupWatches(bldr *builder.Builder) *builder.Builder {
	return bldr.Watches(
		&corev1.PersistentVolumeClaim{},
		handler.EnqueueRequestsFromMapFunc(s.mapPVCToStoragePlanning),
		builder.OnlyMetadata,
		builder.WithPredicates(pvcMetadataChangedPredicate()),
	)
}

func (s *StorageController) permissionReader() client.Reader {
	return util.PermissionReader(s.APIReader, s.Client)
}
