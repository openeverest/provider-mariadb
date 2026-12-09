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
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupv1alpha1 "github.com/openeverest/openeverest/v2/api/backup/v1alpha1"
	commonv1alpha1 "github.com/openeverest/openeverest/v2/api/common/v1alpha1"
)

type fakeBackupDataClient struct {
	keys        []string
	deleted     []string
	missingKeys map[string]bool
}

func (f *fakeBackupDataClient) ListObjectsV2(
	_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options),
) (*s3.ListObjectsV2Output, error) {
	out := &s3.ListObjectsV2Output{}
	for _, key := range f.keys {
		if strings.HasPrefix(key, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(key)})
		}
	}
	return out, nil
}

func (f *fakeBackupDataClient) DeleteObject(
	_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options),
) (*s3.DeleteObjectOutput, error) {
	f.deleted = append(f.deleted, aws.ToString(in.Key))
	return &s3.DeleteObjectOutput{}, nil
}

func (f *fakeBackupDataClient) HeadObject(
	_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options),
) (*s3.HeadObjectOutput, error) {
	key := aws.ToString(in.Key)
	if f.missingKeys[key] {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "not found"}
	}
	return &s3.HeadObjectOutput{}, nil
}

func withBackupDataClient(t *testing.T, keys ...string) *fakeBackupDataClient {
	t.Helper()
	fake := &fakeBackupDataClient{keys: keys, missingKeys: map[string]bool{}}
	original := newBackupDataClient
	newBackupDataClient = func(context.Context, client.Client, *backupv1alpha1.BackupStorage) (backupDataClient, error) {
		return fake, nil
	}
	t.Cleanup(func() { newBackupDataClient = original })
	return fake
}

func logicalCleanupObjects() (*backupv1alpha1.Backup, *mariadbv1alpha1.Backup) {
	started := metav1.NewTime(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	completed := metav1.NewTime(started.Add(2 * time.Minute))
	backup := &backupv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "backup-1", Namespace: "ns"},
		Spec: backupv1alpha1.BackupSpec{
			Origin: backupv1alpha1.BackupOrigin{
				Type:        backupv1alpha1.BackupOriginTypeInstance,
				InstanceRef: &commonv1alpha1.ObjectRef{Name: "db"},
			},
			StorageRef: commonv1alpha1.ObjectRef{Name: "s3"},
		},
		Status: backupv1alpha1.BackupStatus{
			Path:        dbStoragePath,
			CompletedAt: &completed,
		},
	}
	operator := &mariadbv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:              backup.Name,
			Namespace:         backup.Namespace,
			CreationTimestamp: started,
		},
		Status: mariadbv1alpha1.BackupStatus{Conditions: []metav1.Condition{{
			Type:               mariadbv1alpha1.ConditionTypeComplete,
			Status:             metav1.ConditionTrue,
			Reason:             mariadbv1alpha1.ConditionReasonJobComplete,
			LastTransitionTime: completed,
		}}},
	}
	return backup, operator
}

func TestCleanupBackupDeletesLogicalObject(t *testing.T) {
	backup, operator := logicalCleanupObjects()
	jobStart := metav1.NewTime(time.Date(2026, 12, 9, 12, 0, 50, 0, time.UTC))
	jobComplete := metav1.NewTime(time.Date(2026, 12, 9, 12, 1, 20, 0, time.UTC))
	client := withBackupDataClient(t,
		dbStoragePath+"/backup.2026-12-09T11:00:00Z.sql",
		dbStoragePath+"/backup.2026-12-09T12:00:10Z.sql",
		dbStoragePath+"/backup.2026-12-09T12:01:00Z.sql",
		dbStoragePath+"/backup.2026-12-09T13:00:00Z.sql",
	)
	c := newContextWith(t, backup, operator,
		&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: operator.Name, Namespace: operator.Namespace},
			Status: batchv1.JobStatus{
				StartTime:      &jobStart,
				CompletionTime: &jobComplete,
			},
		},
		s3BackupStorage("s3", "https://minio.example.com:9000"))

	done, err := (&MariaDBProvider{}).CleanupBackup(c, backup)
	require.NoError(t, err)
	assert.False(t, done)
	assert.Equal(t, []string{dbStoragePath + "/backup.2026-12-09T12:01:00Z.sql"}, client.deleted)

	done, err = (&MariaDBProvider{}).CleanupBackup(c, backup)
	require.NoError(t, err)
	assert.True(t, done)
}

func TestCleanupBackupRetainLeavesLogicalObject(t *testing.T) {
	backup, operator := logicalCleanupObjects()
	backup.Spec.DeletionPolicy = backupv1alpha1.BackupDeletionPolicyRetain
	client := withBackupDataClient(t, dbStoragePath+"/backup.2026-12-09T12:01:00Z.sql")
	c := newContextWith(t, backup, operator, s3BackupStorage("s3", "https://minio.example.com:9000"))

	_, err := (&MariaDBProvider{}).CleanupBackup(c, backup)
	require.NoError(t, err)
	assert.Empty(t, client.deleted)
}

func TestCleanupBackupRejectsAmbiguousLogicalObjects(t *testing.T) {
	backup, operator := logicalCleanupObjects()
	client := withBackupDataClient(t,
		dbStoragePath+"/backup.2026-12-09T12:00:30Z.sql",
		dbStoragePath+"/backup.2026-12-09T12:01:00Z.sql",
	)
	c := newContextWith(t, backup, operator, s3BackupStorage("s3", "https://minio.example.com:9000"))

	_, err := (&MariaDBProvider{}).CleanupBackup(c, backup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing ambiguous deletion")
	assert.Empty(t, client.deleted)
	assert.NoError(t, c.Get(&mariadbv1alpha1.Backup{}, backup.Name))
}

func TestCleanupBackupDeletesPhysicalObject(t *testing.T) {
	started := metav1.NewTime(time.Date(2026, 12, 9, 12, 1, 0, 0, time.UTC))
	completed := metav1.NewTime(started.Add(time.Minute))
	backup := &backupv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "physical-1", Namespace: "ns"},
		Spec: backupv1alpha1.BackupSpec{
			Origin: backupv1alpha1.BackupOrigin{
				Type:        backupv1alpha1.BackupOriginTypeInstance,
				InstanceRef: &commonv1alpha1.ObjectRef{Name: "db"},
			},
			StorageRef: commonv1alpha1.ObjectRef{Name: "s3"},
			Parameters: &runtime.RawExtension{Raw: []byte(`{"type":"physical"}`)},
		},
		Status: backupv1alpha1.BackupStatus{Path: dbStoragePath},
	}
	operator := &mariadbv1alpha1.PhysicalBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:              backup.Name,
			Namespace:         backup.Namespace,
			CreationTimestamp: started,
		},
		Status: mariadbv1alpha1.PhysicalBackupStatus{
			LastScheduleTime: &started,
			Conditions: []metav1.Condition{{
				Type:               mariadbv1alpha1.ConditionTypeComplete,
				Status:             metav1.ConditionTrue,
				Reason:             mariadbv1alpha1.ConditionReasonJobComplete,
				LastTransitionTime: completed,
			}},
		},
	}
	key := dbStoragePath + "/physicalbackup-20261209120100.xb"
	client := withBackupDataClient(t, key)
	c := newContextWith(t, backup, operator, s3BackupStorage("s3", "https://minio.example.com:9000"))

	_, err := (&MariaDBProvider{}).CleanupBackup(c, backup)
	require.NoError(t, err)
	assert.Equal(t, []string{key}, client.deleted)
}
