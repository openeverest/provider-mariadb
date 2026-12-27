// Copyright (C) 2026 The OpenEverest Contributors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	backupv1alpha1 "github.com/openeverest/openeverest/api/v2/backup/v1alpha1"
	commonv1alpha1 "github.com/openeverest/openeverest/api/v2/common/v1alpha1"
	corev1alpha1 "github.com/openeverest/openeverest/api/v2/core/v1alpha1"
	monitoringv1alpha1 "github.com/openeverest/openeverest/api/v2/monitoring/v1alpha1"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"

	"github.com/openeverest/provider-mariadb/internal/common"
)

// syncHarness is a context for an Instance backed by a fake client that records
// the body of every server-side apply of the MariaDB. The fake client's merge of
// CRDs round-trips through the typed struct, so assertions target the applied
// body; merge semantics are covered by the integration suites.
type syncHarness struct {
	*controller.Context
	applied []map[string]any
}

func newSyncHarness(t *testing.T, topology string, components map[string]corev1alpha1.ComponentSpec, objs ...client.Object) *syncHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, backupv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, monitoringv1alpha1.AddToScheme(scheme))
	require.NoError(t, mariadbv1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	all := map[string]corev1alpha1.ComponentSpec{
		common.ComponentEngine: {Type: common.ComponentTypeMariaDB, Image: "mariadb:12.3"},
	}
	for name, comp := range components {
		all[name] = comp
	}
	in := &corev1alpha1.Instance{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid"},
		Spec:       corev1alpha1.InstanceSpec{Components: all},
	}
	if topology != "" {
		in.Spec.Topology = &corev1alpha1.TopologySpec{Type: topology}
	}

	// A MariaDB the test starts from is one an earlier Sync applied, so the
	// Instance controls it: Apply refuses to take over one it doesn't.
	for _, obj := range objs {
		if mdb, ok := obj.(*mariadbv1alpha1.MariaDB); ok && mdb.Name == in.Name && metav1.GetControllerOf(mdb) == nil {
			controlledByInstance(mdb, in)
		}
	}

	h := &syncHarness{}
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithReturnManagedFields().
		WithObjects(append([]client.Object{in, generatedProvider(t)}, objs...)...).
		WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				data, err := json.Marshal(obj)
				require.NoError(t, err)
				var body map[string]any
				require.NoError(t, json.Unmarshal(data, &body))
				h.applied = append(h.applied, body)
				return cl.Apply(ctx, obj, opts...)
			},
		}).
		Build()
	h.Context = controller.NewContext(context.Background(), cl, in, common.ProviderName)
	return h
}

// controlledByInstance makes the Instance the controller owner of obj, as Apply does
// when it creates it.
func controlledByInstance(obj client.Object, in *corev1alpha1.Instance) {
	obj.SetOwnerReferences(append(obj.GetOwnerReferences(),
		*metav1.NewControllerRef(in, corev1alpha1.GroupVersion.WithKind("Instance"))))
}

// lastSpec returns the spec of the most recent apply.
func (h *syncHarness) lastSpec(t *testing.T) map[string]any {
	t.Helper()
	require.NotEmpty(t, h.applied)
	spec, ok := h.applied[len(h.applied)-1]["spec"].(map[string]any)
	require.True(t, ok)
	return spec
}

// newMetricsSyncHarness is newSyncHarness for an Instance bound to a monitoring
// class that requires metrics.
func newMetricsSyncHarness(t *testing.T, topology string) *syncHarness {
	t.Helper()
	monitoring, objs := metricsMonitoring()
	h := newSyncHarness(t, topology, nil, objs...)
	h.Instance().Spec.Monitoring = monitoring
	return h
}

func TestSyncMariaDB_Repeatable(t *testing.T) {
	h := newSyncHarness(t, "replication", nil)
	require.NoError(t, SyncMariaDB(h.Context))

	engine := h.Instance().Spec.Components[common.ComponentEngine]
	engine.Replicas = ptr.To(int32(5))
	h.Instance().Spec.Components[common.ComponentEngine] = engine
	require.NoError(t, SyncMariaDB(h.Context), "a repeated sync must not fail")

	assert.EqualValues(t, 5, h.lastSpec(t)["replicas"])
	mdb := &mariadbv1alpha1.MariaDB{}
	require.NoError(t, h.Get(mdb, h.Name()))
	assert.Equal(t, int32(5), mdb.Spec.Replicas)
}

func TestSyncMariaDB_PhysicalRestoreResetsGeneratedCredentials(t *testing.T) {
	source := physicalBackup("backup-1")
	source.Namespace = "default"
	source.Status.State = backupv1alpha1.BackupStateSucceeded
	source.Status.Path = dbStoragePath
	source.Status.CompletedAt = ptr.To(metav1.Now())
	storage := s3BackupStorage("s3", "https://minio.example.com:9000")
	storage.Namespace = "default"
	credentials := s3Credentials()
	credentials.Namespace = "default"
	h := newSyncHarness(t, "", nil, source, storage, credentials)
	h.Instance().Spec.DataSource = instanceSeededFrom("backup-1").Spec.DataSource

	require.NoError(t, SyncMariaDB(h.Context))
	require.NoError(t, SyncMariaDB(h.Context), "the reset init container stays declared on later reconciles")

	mdb := &mariadbv1alpha1.MariaDB{}
	require.NoError(t, h.Get(mdb, h.Name()))
	require.NotNil(t, mdb.Spec.BootstrapFrom)
	assert.Equal(t, mariadbv1alpha1.BackupContentTypePhysical, mdb.Spec.BootstrapFrom.BackupContentType)
	require.Len(t, mdb.Spec.InitContainers, 1)
	init := mdb.Spec.InitContainers[0]
	assert.Equal(t, restoreCredentialsInitContainer, init.Name)
	require.Len(t, init.Env, 4)
	assert.Equal(t, userSecretName(h.Name()), init.Env[1].ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, rootSecretName(h.Name()), init.Env[0].ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, restoreCredentialsMarker, init.Env[2].Value)

	assert.True(t, controller.IsNotFound(h.Get(&corev1.Secret{}, rootSecretName(h.Name()))),
		"restoring does not require a source credential Secret to already exist")
}

func TestSyncMariaDB_StopsDeclaringMetricsWhenNoLongerRequired(t *testing.T) {
	h := newMetricsSyncHarness(t, "")
	require.NoError(t, SyncMariaDB(h.Context))
	require.Contains(t, h.lastSpec(t), "metrics")

	h.Instance().Spec.Monitoring = nil
	require.NoError(t, SyncMariaDB(h.Context))
	assert.NotContains(t, h.lastSpec(t), "metrics", "omitting spec.metrics makes the apply remove it")
}

func TestDesiredMariaDB_SchedulingPolicy(t *testing.T) {
	h := newSyncHarness(t, "galera", nil)
	engine := h.Instance().Spec.Components[common.ComponentEngine]
	engine.SchedulingPolicy = &commonv1alpha1.SchedulingPolicy{
		NodeSelector: map[string]string{"disktype": "ssd"},
		Tolerations:  []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}},
		TopologySpreadConstraints: &[]corev1.TopologySpreadConstraint{
			{MaxSkew: 1, TopologyKey: corev1.LabelTopologyZone, WhenUnsatisfiable: corev1.ScheduleAnyway},
			{
				MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.DoNotSchedule,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "custom"}},
			},
		},
	}
	h.Instance().Spec.Components[common.ComponentEngine] = engine

	mdb, err := desiredMariaDB(h.Context)
	require.NoError(t, err)

	assert.Equal(t, map[string]string{"disktype": "ssd"}, mdb.Spec.NodeSelector)
	assert.Equal(t, []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}}, mdb.Spec.Tolerations)
	require.Len(t, mdb.Spec.TopologySpreadConstraints, 2)
	assert.Equal(t, mariadbPodLabels("test"), mdb.Spec.TopologySpreadConstraints[0].LabelSelector.MatchLabels,
		"a constraint without a selector counts the MariaDB pods")
	assert.Equal(t, map[string]string{"app": "custom"}, mdb.Spec.TopologySpreadConstraints[1].LabelSelector.MatchLabels)
	assert.Equal(t, defaultHAAffinity("test"), mdb.Spec.Affinity, "an unset affinity keeps the HA default")
}

func TestDesiredMariaDB_SkipsReplicaStartOutsideReplicationTopology(t *testing.T) {
	userConfig := "[mariadb]\nmax_connections=500\nskip_slave_start=0\n\n"
	tests := []struct {
		topology   string
		userConfig string
		want       *string
	}{
		{topology: "", want: ptr.To(skipReplicaStartCnf)},
		{topology: "galera", want: ptr.To(skipReplicaStartCnf)},
		{topology: "galera", userConfig: userConfig, want: ptr.To("[mariadb]\nmax_connections=500\nskip_slave_start=0\n\n" + skipReplicaStartCnf)},
		// The operator does not restart replicas' replication after a Pod restart.
		{topology: "replication", want: nil},
		{topology: "replication", userConfig: userConfig, want: ptr.To(userConfig)},
	}
	for _, tt := range tests {
		t.Run(tt.topology+"/"+strconv.FormatBool(tt.userConfig != ""), func(t *testing.T) {
			var components map[string]corev1alpha1.ComponentSpec
			if tt.userConfig != "" {
				params, err := json.Marshal(map[string]string{"configuration": tt.userConfig})
				require.NoError(t, err)
				components = map[string]corev1alpha1.ComponentSpec{common.ComponentEngine: {
					Type: common.ComponentTypeMariaDB, Image: "mariadb:12.3", Parameters: &runtime.RawExtension{Raw: params},
				}}
			}
			mdb, err := desiredMariaDB(newSyncHarness(t, tt.topology, components).Context)
			require.NoError(t, err)
			assert.Equal(t, tt.want, mdb.Spec.MyCnf)
		})
	}
}

func TestDesiredMariaDB_NoTopologySpreadByDefault(t *testing.T) {
	h := newSyncHarness(t, "galera", nil)
	mdb, err := desiredMariaDB(h.Context)
	require.NoError(t, err)
	assert.Nil(t, mdb.Spec.TopologySpreadConstraints)
}

func TestSyncMariaDB_LabelsComponentPods(t *testing.T) {
	h := newMetricsSyncHarness(t, "")
	require.NoError(t, SyncMariaDB(h.Context))

	spec := h.lastSpec(t)
	podLabels := func(component string) map[string]any {
		return map[string]any{"labels": map[string]any{
			"core.openeverest.io/component": component,
			"core.openeverest.io/instance":  "test",
			"core.openeverest.io/provider":  common.ProviderName,
		}}
	}
	assert.Equal(t, podLabels(common.ComponentEngine), spec["podMetadata"])
	exporter := spec["metrics"].(map[string]any)["exporter"].(map[string]any)
	assert.Equal(t, map[string]any{"labels": map[string]any{
		"core.openeverest.io/instance": "test",
		"core.openeverest.io/provider": common.ProviderName,
	}}, exporter["podMetadata"])
	assert.Equal(t, []string{common.ComponentEngine}, h.LabelledComponents())
}

func TestSyncMariaDB_KeepsDeclaringImmutableCreationFields(t *testing.T) {
	existing := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: mariadbv1alpha1.MariaDBSpec{
			Storage: mariadbv1alpha1.Storage{StorageClassName: "fast"},
			BootstrapFrom: &mariadbv1alpha1.BootstrapFrom{
				BackupContentType: mariadbv1alpha1.BackupContentTypePhysical,
				S3:                &mariadbv1alpha1.S3{Bucket: "b", Endpoint: "e"},
			},
		},
	}
	h := newSyncHarness(t, "", nil, existing)
	require.NoError(t, SyncMariaDB(h.Context))

	spec := h.lastSpec(t)
	assert.Equal(t, map[string]any{
		"backupContentType": "Physical",
		"s3":                map[string]any{"bucket": "b", "endpoint": "e"},
	}, spec["bootstrapFrom"])
	assert.Equal(t, "fast", spec["storage"].(map[string]any)["storageClassName"])
}

func TestSyncMariaDB_MigratesLegacyFieldOwnership(t *testing.T) {
	h := newSyncHarness(t, "", nil)
	legacy := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       mariadbv1alpha1.MariaDBSpec{Image: "mariadb:11.8", Replicas: 1},
	}
	controlledByInstance(legacy, h.Instance())
	require.NoError(t, h.Client().Create(h.Context.Context(), legacy, client.FieldOwner(legacyFieldManager)))
	require.NoError(t, h.Get(legacy, h.Name()))
	require.True(t, hasLegacyUpdateManager(legacy.ManagedFields))

	require.NoError(t, SyncMariaDB(h.Context))

	mdb := &mariadbv1alpha1.MariaDB{}
	require.NoError(t, h.Get(mdb, h.Name()))
	assert.False(t, hasLegacyUpdateManager(mdb.ManagedFields), "legacy Update ownership must be handed over")
	var owners []string
	for _, e := range mdb.ManagedFields {
		owners = append(owners, e.Manager+"/"+string(e.Operation))
	}
	assert.Contains(t, owners, applyFieldManager+"/Apply")
	assert.Equal(t, "mariadb:12.3", mdb.Spec.Image)
}

// The applied object must only carry fields the provider set: zero values of
// the operator's non-omitempty fields would take ownership of, and clobber,
// operator defaults.
func TestToApplyObject_OnlyDeclaresProviderFields(t *testing.T) {
	for _, topology := range []string{"", "galera", "replication"} {
		t.Run("topology="+topology, func(t *testing.T) {
			h := newMetricsSyncHarness(t, topology)
			desired, err := desiredMariaDB(h.Context)
			require.NoError(t, err)
			obj, err := toApplyObject(h.Context, desired)
			require.NoError(t, err)

			assertNoEmptyStrings(t, obj.Object, "")
			spec := obj.Object["spec"].(map[string]any)
			switch topology {
			case "galera":
				assert.Equal(t, map[string]any{
					"enabled": true, "providerOptions": map[string]any{"pc.recovery": "false"},
				}, spec["galera"])
			case "replication":
				assert.Equal(t, map[string]any{"enabled": true, "semiSyncBootAsReplica": true}, spec["replication"])
			}
			metrics := spec["metrics"].(map[string]any)
			assert.NotContains(t, metrics, "passwordSecretKeyRef")
			assert.Equal(t, "MariaDB", obj.GetKind())
		})
	}
}

func assertNoEmptyStrings(t *testing.T, v any, path string) {
	t.Helper()
	switch val := v.(type) {
	case string:
		assert.NotEmpty(t, val, "empty string at %s", path)
	case map[string]any:
		for k, child := range val {
			assertNoEmptyStrings(t, child, path+"."+k)
		}
	case []any:
		for _, child := range val {
			assertNoEmptyStrings(t, child, path+"[]")
		}
	}
}

func TestPruneUnset(t *testing.T) {
	got := map[string]any{
		"keepFalse": false,
		"keepZero":  int64(0),
		"dropNil":   nil,
		"dropEmpty": "",
		"nested": map[string]any{
			"initContainer": map[string]any{"image": ""},
			"enabled":       true,
		},
		"dropEmptyList": []any{},
		"list":          []any{map[string]any{"drop": "", "keep": "x"}},
	}
	pruneUnset(got)
	assert.Equal(t, map[string]any{
		"keepFalse": false,
		"keepZero":  int64(0),
		"nested":    map[string]any{"enabled": true},
		"list":      []any{map[string]any{"keep": "x"}},
	}, got)
}

func TestHasLegacyUpdateManager(t *testing.T) {
	assert.False(t, hasLegacyUpdateManager(nil))
	assert.False(t, hasLegacyUpdateManager([]metav1.ManagedFieldsEntry{
		{Manager: applyFieldManager, Operation: metav1.ManagedFieldsOperationApply},
		{Manager: "mariadb-operator", Operation: metav1.ManagedFieldsOperationUpdate},
		{Manager: legacyFieldManager, Operation: metav1.ManagedFieldsOperationUpdate, Subresource: "status"},
	}))
	assert.True(t, hasLegacyUpdateManager([]metav1.ManagedFieldsEntry{
		{Manager: legacyFieldManager, Operation: metav1.ManagedFieldsOperationUpdate},
	}))
}

func TestCleanupMariaDB_DeletesDataPVCs(t *testing.T) {
	pvc := func(name string, labels map[string]string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: labels}}
	}
	withRole := func(labels map[string]string, role string) map[string]string {
		labels["pvc.k8s.mariadb.com/role"] = role
		return labels
	}
	secret := func(name string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
	}
	h := newSyncHarness(t, "galera", nil,
		&mariadbv1alpha1.MariaDB{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}},
		pvc("storage-test-0", withRole(mariadbPodLabels("test"), "storage")),
		pvc("galera-test-0", withRole(mariadbPodLabels("test"), "config")),
		pvc("storage-other-0", withRole(mariadbPodLabels("other"), "storage")),
		pvc("test-maxscale-0", maxScalePodLabels(maxScaleName("test"))),
		pvc("backup-staging", map[string]string{"app.kubernetes.io/instance": "test"}),
		secret(userSecretName("test")),
		secret(rootSecretName("test")),
		secret(userSecretName("other")),
	)

	require.NoError(t, CleanupMariaDB(h.Context))

	pvcs := &corev1.PersistentVolumeClaimList{}
	require.NoError(t, h.List(pvcs))
	var names []string
	for _, p := range pvcs.Items {
		names = append(names, p.Name)
	}
	assert.ElementsMatch(t, []string{"storage-other-0", "test-maxscale-0", "backup-staging"}, names,
		"only the Instance's MariaDB PVCs are deleted")

	exists, err := h.Exists(&mariadbv1alpha1.MariaDB{}, "test")
	require.NoError(t, err)
	assert.False(t, exists)

	for _, name := range []string{userSecretName("test"), rootSecretName("test")} {
		assert.False(t, secretExists(t, h, name), name)
	}
	assert.True(t, secretExists(t, h, userSecretName("other")))
	require.NoError(t, CleanupMariaDB(h.Context), "a repeated cleanup must not fail")
}

func TestCleanupMariaDB_OrphanRetainsDataPVCs(t *testing.T) {
	pvc := func(name string, labels map[string]string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: labels}}
	}
	h := newSyncHarness(t, "galera", nil,
		&mariadbv1alpha1.MariaDB{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}},
		pvc("storage-test-0", mariadbPodLabels("test")),
		pvc("galera-test-0", mariadbPodLabels("test")),
		pvc("storage-other-0", mariadbPodLabels("other")),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: userSecretName("test"), Namespace: "default"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: rootSecretName("test"), Namespace: "default"}},
	)
	h.Instance().Spec.DeletionPolicy = corev1alpha1.InstanceDeletionPolicyOrphan

	require.NoError(t, CleanupMariaDB(h.Context))

	pvcs := &corev1.PersistentVolumeClaimList{}
	require.NoError(t, h.List(pvcs))
	var names []string
	for _, p := range pvcs.Items {
		names = append(names, p.Name)
	}
	assert.ElementsMatch(t, []string{"storage-test-0", "galera-test-0", "storage-other-0"}, names)

	exists, err := h.Exists(&mariadbv1alpha1.MariaDB{}, "test")
	require.NoError(t, err)
	assert.False(t, exists, "Orphan stops PVC cleanup, not engine cleanup")
	assert.True(t, secretExists(t, h, userSecretName("test")))
	assert.True(t, secretExists(t, h, rootSecretName("test")))
}

func TestCleanupMariaDB_StorageReclaimPolicy(t *testing.T) {
	for _, tc := range []struct {
		policy   string
		orphan   bool
		retained bool
	}{
		{policy: ""},
		{policy: "Delete"},
		{policy: "Retain", retained: true},
		{policy: "Delete", orphan: true},
		{policy: "Retain", orphan: true, retained: true},
	} {
		t.Run(fmt.Sprintf("policy %q orphan %t", tc.policy, tc.orphan), func(t *testing.T) {
			pvc := func(name string, labels map[string]string) *corev1.PersistentVolumeClaim {
				return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: labels}}
			}
			// Copied from userSecretRef, so owned by the Instance.
			copied := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: userSecretName("test"), Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "core.openeverest.io/v1alpha1", Kind: "Instance", Name: "test", UID: "uid"}},
			}}
			h := newSyncHarness(t, "galera", nil, copied,
				pvc("storage-test-0", mariadbPodLabels("test")),
				pvc("galera-test-0", mariadbPodLabels("test")),
			)
			engine := h.Instance().Spec.Components[common.ComponentEngine]
			engine.Parameters = &runtime.RawExtension{Raw: []byte(`{"storageReclaimPolicy":"` + tc.policy + `"}`)}
			h.Instance().Spec.Components[common.ComponentEngine] = engine
			if tc.orphan {
				h.Instance().Spec.DeletionPolicy = corev1alpha1.InstanceDeletionPolicyOrphan
			}

			require.NoError(t, CleanupMariaDB(h.Context))

			pvcs := &corev1.PersistentVolumeClaimList{}
			require.NoError(t, h.List(pvcs))
			if !tc.retained {
				assert.Empty(t, pvcs.Items)
				assert.False(t, secretExists(t, h, userSecretName("test")))
				return
			}
			assert.Len(t, pvcs.Items, 2)
			secret := &corev1.Secret{}
			require.NoError(t, h.Get(secret, userSecretName("test")))
			assert.Empty(t, secret.OwnerReferences, "garbage collection must not remove a retained Secret")
		})
	}
}

func secretExists(t *testing.T, h *syncHarness, name string) bool {
	t.Helper()
	exists, err := h.Exists(&corev1.Secret{}, name)
	require.NoError(t, err)
	return exists
}
