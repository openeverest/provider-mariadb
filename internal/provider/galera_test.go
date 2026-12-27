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
	"testing"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-mariadb/internal/common"
)

// newTopologyContext builds a controller.Context for an Instance with the given
// topology type and optional engine replica count. Extra objects (e.g. an
// existing MariaDB CR) are seeded into the fake client.
func newTopologyContext(t *testing.T, topology string, replicas *int32, objs ...client.Object) *controller.Context {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := mariadbv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add mariadb scheme: %v", err)
	}

	instance := &corev1alpha1.Instance{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: corev1alpha1.InstanceSpec{
			Components: map[string]corev1alpha1.ComponentSpec{
				common.ComponentEngine: {Type: common.ComponentTypeMariaDB, Replicas: replicas},
			},
		},
	}
	if topology != "" {
		instance.Spec.Topology = &corev1alpha1.TopologySpec{Type: topology}
	}

	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance)
	if len(objs) > 0 {
		builder = builder.WithObjects(objs...)
	}
	return controller.NewContext(context.Background(), builder.Build(), instance, common.ProviderName)
}

func existingMariaDB(galera bool) *mariadbv1alpha1.MariaDB {
	mdb := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
	}
	if galera {
		mdb.Spec.Galera = &mariadbv1alpha1.Galera{Enabled: true}
	}
	return mdb
}

func TestDefaultReplicas(t *testing.T) {
	if got := defaultReplicas(newTopologyContext(t, "", nil)); got != 1 {
		t.Errorf("standalone default = %d, want 1", got)
	}
	if got := defaultReplicas(newTopologyContext(t, "galera", nil)); got != 3 {
		t.Errorf("galera default = %d, want 3", got)
	}
	if got := defaultReplicas(newTopologyContext(t, "replication", nil)); got != 3 {
		t.Errorf("replication default = %d, want 3", got)
	}
}

func TestDefaultHAAffinity(t *testing.T) {
	aff := defaultHAAffinity("my-instance")
	if aff == nil || aff.PodAntiAffinity == nil {
		t.Fatalf("expected pod anti-affinity, got %+v", aff)
	}
	preferred := aff.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	if len(preferred) != 1 {
		t.Fatalf("expected 1 preferred term (soft), got %d", len(preferred))
	}
	if len(aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 0 {
		t.Errorf("expected no required terms (must stay soft)")
	}
	term := preferred[0].PodAffinityTerm
	if term.TopologyKey != "kubernetes.io/hostname" {
		t.Errorf("unexpected topology key: %q", term.TopologyKey)
	}
	if term.LabelSelector == nil || len(term.LabelSelector.MatchExpressions) != 1 ||
		term.LabelSelector.MatchExpressions[0].Values[0] != "my-instance" {
		t.Errorf("label selector not scoped to the instance: %+v", term.LabelSelector)
	}
}

func TestValidateReferences_TopologyImmutable(t *testing.T) {
	tests := []struct {
		name     string
		topology string
		existing *mariadbv1alpha1.MariaDB
		wantErr  bool
	}{
		{name: "no existing MariaDB is fine", topology: "galera", existing: nil, wantErr: false},
		{name: "galera stays galera", topology: "galera", existing: existingMariaDB(true), wantErr: false},
		{name: "standalone stays standalone", topology: "", existing: existingMariaDB(false), wantErr: false},
		{name: "standalone -> galera rejected", topology: "galera", existing: existingMariaDB(false), wantErr: true},
		{name: "galera -> standalone rejected", topology: "", existing: existingMariaDB(true), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			replicas := ptr.To(int32(1))
			if tt.topology == "galera" {
				replicas = ptr.To(int32(3))
			}
			objs := []client.Object{versionCatalogProvider()}
			if tt.existing != nil {
				objs = append(objs, tt.existing)
			}
			errs, err := New().ValidateReferences(newTopologyContext(t, tt.topology, replicas, objs...))
			if err != nil {
				t.Fatalf("ValidateReferences() error = %v", err)
			}
			if (len(errs) > 0) != tt.wantErr {
				t.Fatalf("ValidateReferences() errs = %v, wantErr %v", errs, tt.wantErr)
			}
		})
	}
}

func TestSyncMariaDB_GaleraConfigVolumeStorageClass(t *testing.T) {
	class := func(mdb *mariadbv1alpha1.MariaDB) *string {
		template := mdb.Spec.Galera.Config.VolumeClaimTemplate
		if template == nil {
			return nil
		}
		return template.StorageClassName
	}
	sync := func(t *testing.T, storageClass *string, objs ...client.Object) *mariadbv1alpha1.MariaDB {
		t.Helper()
		h := newSyncHarness(t, "galera", nil, objs...)
		engine := h.Instance().Spec.Components[common.ComponentEngine]
		engine.Storage = &corev1alpha1.Storage{Size: resource.MustParse("10Gi"), StorageClass: storageClass}
		h.Instance().Spec.Components[common.ComponentEngine] = engine
		require.NoError(t, SyncMariaDB(h.Context))
		require.NoError(t, SyncMariaDB(h.Context), "a later sync must keep it declared")
		mdb := &mariadbv1alpha1.MariaDB{}
		require.NoError(t, h.Get(mdb, h.Name()))
		return mdb
	}

	assert.Equal(t, ptr.To("fast"), class(sync(t, ptr.To("fast"))), "a new cluster uses the Instance's class")
	assert.Nil(t, class(sync(t, nil)), "no class chosen")

	existing := existingMariaDB(true)
	existing.Spec.Galera.Config.VolumeClaimTemplate = galeraConfigVolume("old")
	assert.Equal(t, ptr.To("old"), class(sync(t, ptr.To("fast"), existing)), "the template is immutable")
}
