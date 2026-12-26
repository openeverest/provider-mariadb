// Copyright (C) 2026 The OpenEverest Contributors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package provider

import (
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-mariadb/definition/components"
	"github.com/openeverest/provider-mariadb/internal/common"
)

// retainData reports whether the data volumes and credential Secrets outlive
// the Instance. A storageReclaimPolicy that is set decides alone. When it is
// not set, deletionPolicy Orphan keeps them, as it did before the parameter
// existed. Parameters that cannot be read keep the data.
func retainData(in *corev1alpha1.Instance) bool {
	var params components.MariadbParameters
	if engine := in.Spec.Components[common.ComponentEngine]; engine.Parameters != nil && engine.Parameters.Raw != nil {
		if err := json.Unmarshal(engine.Parameters.Raw, &params); err != nil {
			return true
		}
	}
	if params.StorageReclaimPolicy == "" {
		return in.Spec.DeletionPolicy == corev1alpha1.InstanceDeletionPolicyOrphan
	}
	return params.StorageReclaimPolicy != components.StorageReclaimDelete
}

// releaseCredentialSecrets removes the Instance's ownership of the credential
// Secrets copied from userSecretRef, so garbage collection keeps them together
// with the retained volumes. The ones the operator generates have no owner.
func releaseCredentialSecrets(c *controller.Context) error {
	for _, name := range []string{userSecretName(c.Name()), rootSecretName(c.Name())} {
		secret := &corev1.Secret{}
		if err := c.Get(secret, name); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return fmt.Errorf("get credential Secret %q: %w", name, err)
		}
		owners := len(secret.OwnerReferences)
		secret.OwnerReferences = slices.DeleteFunc(secret.OwnerReferences, func(o metav1.OwnerReference) bool {
			return o.Kind == "Instance" && o.Name == c.Name()
		})
		if len(secret.OwnerReferences) == owners {
			continue
		}
		if err := c.Client().Update(c.Context(), secret); err != nil {
			return fmt.Errorf("release credential Secret %q: %w", name, err)
		}
	}
	return nil
}

// deleteData removes the data volumes and the provider's credential Secrets.
// The MaxScale volumes only cache its configuration; the operator's finalizer
// removes them with the MaxScale resource whatever the policy.
func deleteData(c *controller.Context) error {
	// The StatefulSet labels its PVCs with its selector labels, so this matches
	// the storage and Galera config PVCs, and no backup or restore PVC. A PVC
	// still mounted is removed once its pod is gone.
	if err := c.Client().DeleteAllOf(c.Context(), &corev1.PersistentVolumeClaim{},
		client.InNamespace(c.Namespace()), client.MatchingLabels(mariadbPodLabels(c.Name()))); err != nil {
		return fmt.Errorf("delete PVCs: %w", err)
	}
	for _, name := range []string{userSecretName(c.Name()), rootSecretName(c.Name())} {
		if ref := c.Instance().Spec.UserSecretRef; ref != nil && ref.Name == name {
			continue
		}
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: c.Namespace(),
		}}
		if err := c.Client().Delete(c.Context(), secret); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete MariaDB credential Secret %q: %w", name, err)
		}
	}
	return nil
}
