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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/openeverest/openeverest/v2/provider-runtime/controller"
)

// ensureUserCredentials copies the user-supplied bootstrap credentials into
// the Secrets named by the MariaDB spec. Existing canonical Secrets are kept,
// so reconciliation cannot overwrite an operator rotation. The source Secret
// is never owned or modified by the provider.
func ensureUserCredentials(c *controller.Context) error {
	ref := c.Instance().Spec.UserSecretRef
	if ref == nil {
		return nil
	}

	source := &corev1.Secret{}
	if err := c.Get(source, ref.Name); err != nil {
		return fmt.Errorf("get user credentials Secret %q: %w", ref.Name, err)
	}
	if err := ensureCredentialSecret(c, source, userSecretName(c.Name()), userPasswordSecretKey); err != nil {
		return err
	}
	if _, ok := secretValue(source, rootPasswordSecretKey); ok {
		return ensureCredentialSecret(c, source, rootSecretName(c.Name()), rootPasswordSecretKey)
	}
	return nil
}

func ensureCredentialSecret(c *controller.Context, source *corev1.Secret, targetName, key string) error {
	target := &corev1.Secret{}
	if err := c.Get(target, targetName); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get target credential Secret %q: %w", targetName, err)
	}

	value, ok := secretValue(source, key)
	if !ok {
		return fmt.Errorf("source credentials Secret %q has no %q key", source.Name, key)
	}
	target = &corev1.Secret{
		ObjectMeta: c.ObjectMeta(targetName),
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{key: value},
	}
	if !retainData(c.Instance()) {
		if err := controllerutil.SetControllerReference(c.Instance(), target, c.Client().Scheme()); err != nil {
			return fmt.Errorf("set owner reference on credential Secret %q: %w", targetName, err)
		}
	}
	if err := c.Client().Create(c.Context(), target); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("create target credential Secret %q: %w", targetName, err)
	}
	return nil
}

func secretValue(secret *corev1.Secret, key string) ([]byte, bool) {
	if value, ok := secret.Data[key]; ok {
		return value, true
	}
	value, ok := secret.StringData[key]
	return []byte(value), ok
}
