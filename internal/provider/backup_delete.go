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
	"fmt"
	"path"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupv1alpha1 "github.com/openeverest/openeverest/v2/api/backup/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"
)

const backupObjectTimeTolerance = 2 * time.Second

type backupDataClient interface {
	s3.ListObjectsV2APIClient
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

var newBackupDataClient = func(
	ctx context.Context, c client.Client, storage *backupv1alpha1.BackupStorage,
) (backupDataClient, error) {
	return controller.NewS3Client(ctx, c, storage)
}

func purgeBackupData(
	c *controller.Context,
	backup *backupv1alpha1.Backup,
	backupType string,
	startedAt, completedAt *metav1.Time,
) error {
	if c.ShouldRetainBackupData(backup) {
		return nil
	}
	// Existing unit fixtures and older failed Backups may not have reached
	// storage resolution. There is no object to purge without a storage ref.
	if backup.Spec.StorageRef.Name == "" {
		return nil
	}

	storage, err := c.BackupStorage(backup.Spec.StorageRef.Name)
	if err != nil {
		return fmt.Errorf("get BackupStorage %q: %w", backup.Spec.StorageRef.Name, err)
	}
	location := c.BackupLocation(backup, storage)
	s3Location, err := backupS3(c, backup)
	if err != nil {
		return err
	}
	if s3Location == nil {
		return fmt.Errorf("backup %q has no S3 location", backup.Name)
	}
	if location == "" {
		location = s3Location.Prefix
	}

	s3c, err := newBackupDataClient(c.Context(), c.Client(), storage)
	if err != nil {
		return fmt.Errorf("build S3 client: %w", err)
	}
	prefix := s3Location.Prefix
	objects, err := listStoredObjects(c.Context(), s3c, s3Location.Bucket, withTrailingSlash(prefix))
	if err != nil {
		return fmt.Errorf("list backup objects under %q: %w", prefix, err)
	}

	keys := backupObjectKeys(objects, backupType, startedAt, completedAt)
	switch len(keys) {
	case 0:
		return nil
	case 1:
		// The exact key is safer than deleting the whole directory, which is
		// shared by other on-demand and scheduled backups.
		key := path.Join(prefix, keys[0])
		if _, err := s3c.DeleteObject(c.Context(), &s3.DeleteObjectInput{
			Bucket: aws.String(s3Location.Bucket),
			Key:    aws.String(key),
		}); err != nil {
			return fmt.Errorf("delete backup object %q: %w", key, err)
		}
		return nil
	default:
		return fmt.Errorf(
			"backup %q matches %d objects in %q between %s and %s; refusing ambiguous deletion",
			backup.Name, len(keys), location, formatTime(startedAt), formatTime(completedAt),
		)
	}
}

func backupObjectKeys(
	objects []storedObject,
	backupType string,
	startedAt, completedAt *metav1.Time,
) []string {
	var keys []string
	for _, object := range objects {
		objectType, objectTime, ok := parseBackupFileName(path.Base(object.key))
		if !ok || objectType != backupType || inBinlogDir(object.key) {
			continue
		}
		if startedAt != nil && objectTime.Before(startedAt.Time.Add(-backupObjectTimeTolerance)) {
			continue
		}
		if completedAt != nil && objectTime.After(completedAt.Time.Add(backupObjectTimeTolerance)) {
			continue
		}
		keys = append(keys, object.key)
	}
	return keys
}

func withTrailingSlash(prefix string) string {
	if prefix == "" || prefix[len(prefix)-1] == '/' {
		return prefix
	}
	return prefix + "/"
}

func formatTime(value *metav1.Time) string {
	if value == nil {
		return "<unset>"
	}
	return value.Time.UTC().Format(time.RFC3339)
}
