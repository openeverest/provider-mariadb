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
	"maps"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-mariadb/definition"
)

const (
	// standaloneDefaultReplicas is the default node count for the standalone topology.
	standaloneDefaultReplicas int32 = 1
	// galeraDefaultReplicas is the default node count for the Galera topology.
	// Galera needs an odd number of nodes (>= 3) to maintain quorum.
	galeraDefaultReplicas int32 = 3

	// primaryServiceSuffix is appended to the instance name to form the operator's
	// primary Service (<name>-primary), which routes writes to the current primary.
	primaryServiceSuffix = "-primary"

	// galeraPCRecoveryOption lets nodes that all stopped at once form a cluster
	// again on their own. That cluster has no valid state UUID, so a node that
	// needs a state transfer can never join it. With the option off the operator
	// recovers the cluster instead, from the node with the latest data. See
	// https://github.com/mariadb-operator/mariadb-operator/issues/1946.
	galeraPCRecoveryOption = "pc.recovery"

	// galeraRecoveryToken approves galeraPCRecoveryOption for a running cluster.
	galeraRecoveryToken = "galera-full-outage-recovery"
)

// isGaleraTopology reports whether the Instance selects the Galera HA topology.
// A missing topology defaults to standalone.
func isGaleraTopology(c *controller.Context) bool {
	return c.Instance().GetTopologyType() == string(definition.TopologyTypeGalera)
}

// defaultReplicas returns the default replica count applied when the user leaves
// engine.replicas unset, based on the selected topology.
func defaultReplicas(c *controller.Context) int32 {
	return topologyDefaultReplicas(c.Instance().GetTopologyType())
}

// topologyDefaultReplicas returns the default node count of a topology.
func topologyDefaultReplicas(topology string) int32 {
	switch definition.TopologyType(topology) {
	case definition.TopologyTypeGalera:
		return galeraDefaultReplicas
	case definition.TopologyTypeReplication:
		return replicationDefaultReplicas
	default:
		return standaloneDefaultReplicas
	}
}

// defaultHAAffinity returns a soft (preferred) pod anti-affinity that spreads
// MariaDB pods across nodes for HA without blocking scheduling on clusters with
// fewer nodes than replicas. It is applied only when the user provides no
// explicit affinity, and matches the operator's own pod instance label.
func defaultHAAffinity(instanceName string) *mariadbv1alpha1.AffinityConfig {
	return &mariadbv1alpha1.AffinityConfig{
		Affinity: mariadbv1alpha1.Affinity{
			PodAntiAffinity: &mariadbv1alpha1.PodAntiAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []mariadbv1alpha1.WeightedPodAffinityTerm{
					{
						Weight: 1,
						PodAffinityTerm: mariadbv1alpha1.PodAffinityTerm{
							TopologyKey: "kubernetes.io/hostname",
							LabelSelector: &mariadbv1alpha1.LabelSelector{
								MatchExpressions: []mariadbv1alpha1.LabelSelectorRequirement{
									{
										Key:      "app.kubernetes.io/instance",
										Operator: metav1.LabelSelectorOpIn,
										Values:   []string{instanceName},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

// approveGaleraOptions keeps the Galera options of a running cluster until a
// change is approved: the operator restarts every node to apply them. An
// approved data-plane update restarts them anyway, so it carries the change.
func approveGaleraOptions(c *controller.Context, existing, desired *mariadbv1alpha1.MariaDB) {
	if existing.Spec.Galera == nil || desired.Spec.Galera == nil ||
		maps.Equal(existing.Spec.Galera.ProviderOptions, desired.Spec.Galera.ProviderOptions) {
		return
	}
	if ptr.Deref(desired.Spec.UpdateStrategy.AutoUpdateDataPlane, false) {
		return
	}
	if !c.RequestMaintenance(galeraRecoveryToken,
		"Let the cluster recover after all its nodes stop at once (rolling restart)",
		controller.MaintenanceRollingRestart) {
		desired.Spec.Galera.ProviderOptions = maps.Clone(existing.Spec.Galera.ProviderOptions)
	}
}

// galeraConfigVolume returns the operator's default volume for the Galera
// configuration files with the Instance's storage class. Left to the operator,
// it uses the cluster's default class, and stays pending when there is none.
func galeraConfigVolume(storageClass string) *mariadbv1alpha1.VolumeClaimTemplate {
	return &mariadbv1alpha1.VolumeClaimTemplate{
		PersistentVolumeClaimSpec: mariadbv1alpha1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To(storageClass),
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("100Mi")},
			},
		},
	}
}
