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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	backupv1alpha1 "github.com/openeverest/openeverest/v2/api/backup/v1alpha1"
	commonv1alpha1 "github.com/openeverest/openeverest/v2/api/common/v1alpha1"
	openeverestcommon "github.com/openeverest/openeverest/v2/pkg/common"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"
)

func TestEnsureUserCredentials(t *testing.T) {
	source := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "supplied", Namespace: "default"},
		Data: map[string][]byte{
			userPasswordSecretKey: []byte(`p@ss:/?#[]`),
			rootPasswordSecretKey: []byte("root-password"),
		},
	}
	h := newSyncHarness(t, "", nil, source)
	h.Instance().Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: source.Name}

	require.NoError(t, ensureUserCredentials(h.Context))

	user := &corev1.Secret{}
	require.NoError(t, h.Get(user, userSecretName(h.Name())))
	assert.Equal(t, source.Data[userPasswordSecretKey], user.Data[userPasswordSecretKey])
	require.Len(t, user.OwnerReferences, 1)
	assert.Equal(t, "test", user.OwnerReferences[0].Name)

	root := &corev1.Secret{}
	require.NoError(t, h.Get(root, rootSecretName(h.Name())))
	assert.Equal(t, source.Data[rootPasswordSecretKey], root.Data[rootPasswordSecretKey])
	require.Len(t, root.OwnerReferences, 1)

	unchanged := &corev1.Secret{}
	require.NoError(t, h.Get(unchanged, source.Name))
	assert.Equal(t, source.Data, unchanged.Data)

	user.Data[userPasswordSecretKey] = []byte("rotated")
	require.NoError(t, h.Client().Update(h.Context.Context(), user))
	require.NoError(t, ensureUserCredentials(h.Context))
	require.NoError(t, h.Get(user, userSecretName(h.Name())))
	assert.Equal(t, []byte("rotated"), user.Data[userPasswordSecretKey], "reconcile keeps later rotations")
}

func TestEnsureUserCredentialsGeneratesRootWhenNotSupplied(t *testing.T) {
	source := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "supplied", Namespace: "default"},
		Data:       map[string][]byte{userPasswordSecretKey: []byte("application")},
	}
	h := newSyncHarness(t, "", nil, source)
	h.Instance().Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: source.Name}

	require.NoError(t, ensureUserCredentials(h.Context))
	require.NoError(t, h.Get(&corev1.Secret{}, userSecretName(h.Name())))
	assert.True(t, controller.IsNotFound(h.Get(&corev1.Secret{}, rootSecretName(h.Name()))))
}

func TestValidateUserSecretReference(t *testing.T) {
	credentialSecret := func(data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "supplied",
				Namespace: "default",
				Labels:    map[string]string{openeverestcommon.OpenEverestDefinitionLabel: "user"},
			},
			Data: data,
		}
	}
	backup := func(origin backupv1alpha1.BackupOriginType, params string) *backupv1alpha1.Backup {
		return &backupv1alpha1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: "backup", Namespace: "default"},
			Spec: backupv1alpha1.BackupSpec{
				Origin:     backupv1alpha1.BackupOrigin{Type: origin, InstanceRef: &commonv1alpha1.ObjectRef{Name: "source"}},
				Parameters: &runtime.RawExtension{Raw: []byte(params)},
			},
		}
	}
	seed := func(b *backupv1alpha1.Backup) *backupv1alpha1.DataSource {
		return &backupv1alpha1.DataSource{
			Type: backupv1alpha1.DataSourceTypeBackup,
			Backup: &backupv1alpha1.DataSourceBackup{
				BackupRef: commonv1alpha1.ObjectRef{Name: b.Name},
			},
		}
	}

	t.Run("valid initial credentials", func(t *testing.T) {
		h := newSyncHarness(t, "", nil, credentialSecret(map[string][]byte{
			userPasswordSecretKey: []byte("application"),
			rootPasswordSecretKey: []byte("root"),
		}))
		h.Instance().Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: "supplied"}
		errs, err := validateUserSecretReference(h.Context)
		require.NoError(t, err)
		assert.Empty(t, errs)
	})

	t.Run("rejects missing application password", func(t *testing.T) {
		h := newSyncHarness(t, "", nil, credentialSecret(map[string][]byte{
			rootPasswordSecretKey: []byte("root"),
		}))
		h.Instance().Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: "supplied"}
		errs, err := validateUserSecretReference(h.Context)
		require.NoError(t, err)
		require.NotEmpty(t, errs)
	})

	t.Run("rejects SQL-unsafe application password", func(t *testing.T) {
		h := newSyncHarness(t, "", nil, credentialSecret(map[string][]byte{
			userPasswordSecretKey: []byte(`pa'ss\word`),
		}))
		h.Instance().Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: "supplied"}
		errs, err := validateUserSecretReference(h.Context)
		require.NoError(t, err)
		require.NotEmpty(t, errs)
		assert.Contains(t, errs.ToAggregate().Error(), "SQL bootstrap")
	})

	t.Run("rejects supplied credentials for a logical live backup", func(t *testing.T) {
		b := backup(backupv1alpha1.BackupOriginTypeInstance, `{"type":"logical"}`)
		h := newSyncHarness(t, "", nil, credentialSecret(map[string][]byte{
			userPasswordSecretKey: []byte("application"),
		}), b)
		h.Instance().Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: "supplied"}
		h.Instance().Spec.DataSource = seed(b)
		errs, err := validateUserSecretReference(h.Context)
		require.NoError(t, err)
		require.NotEmpty(t, errs)
		assert.Contains(t, errs.ToAggregate().Error(), "logical backup")
	})

	t.Run("allows physical restore with generated target credentials", func(t *testing.T) {
		b := backup(backupv1alpha1.BackupOriginTypeInstance, `{"type":"physical"}`)
		h := newSyncHarness(t, "", nil, credentialSecret(map[string][]byte{
			userPasswordSecretKey: []byte("application"),
		}), b)
		h.Instance().Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: "supplied"}
		h.Instance().Spec.DataSource = seed(b)
		errs, err := validateUserSecretReference(h.Context)
		require.NoError(t, err)
		assert.Empty(t, errs)
	})

	t.Run("requires both passwords for an external logical restore", func(t *testing.T) {
		b := backup(backupv1alpha1.BackupOriginTypeExternal, `{"type":"logical"}`)
		h := newSyncHarness(t, "", nil, credentialSecret(map[string][]byte{
			userPasswordSecretKey: []byte("application"),
		}), b)
		h.Instance().Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: "supplied"}
		h.Instance().Spec.DataSource = seed(b)
		errs, err := validateUserSecretReference(h.Context)
		require.NoError(t, err)
		require.NotEmpty(t, errs)
		assert.Contains(t, errs.ToAggregate().Error(), rootPasswordSecretKey)
	})
}

func TestCleanupMariaDB_PreservesUserSuppliedSecret(t *testing.T) {
	name := userSecretName("test")
	h := newSyncHarness(t, "", nil, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
	})
	h.Instance().Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: name}

	require.NoError(t, CleanupMariaDB(h.Context))
	secret := &corev1.Secret{}
	require.NoError(t, h.Get(secret, name))
}
