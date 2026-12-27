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
	"cmp"
	"fmt"
	"strings"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	"github.com/mariadb-operator/mariadb-operator/v26/pkg/builder"
	labels "github.com/mariadb-operator/mariadb-operator/v26/pkg/builder/labels"
	"github.com/mariadb-operator/mariadb-operator/v26/pkg/statefulset"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/openeverest/openeverest/api/v2/contract"
	corev1alpha1 "github.com/openeverest/openeverest/api/v2/core/v1alpha1"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"

	"github.com/openeverest/provider-mariadb/internal/common"
)

const (
	// metricsExporterComponentType is the component type in the provider spec
	// that pins the mysqld-exporter image.
	metricsExporterComponentType = "mysqld-exporter"

	// metricsKind is the kind of the mariadb component type, as declared in
	// definition/provider.yaml.
	metricsKind = "mariadb"

	// metricsProbePath is the mysqld-exporter multi-target endpoint: it
	// scrapes the MariaDB named by the target query parameter.
	metricsProbePath = "/probe"

	// mariadbLogType covers the server error stream emitted by the mariadb
	// container's stdout and stderr, including entrypoint messages.
	mariadbLogType = "mariadb/server"
	// auditLogType covers server_audit records when enabled in my.cnf. They
	// share the MariaDB container stream with server logs.
	auditLogType = "audit"

	defaultMariaDBPort = 3306
)

var (
	// The GVKs below are read as unstructured: the client does not cache
	// unstructured objects, so a get needs no list/watch RBAC and no
	// cluster-wide informer, and an absent CRD is a NoMatch error.
	deploymentGVK      = appsv1.SchemeGroupVersion.WithKind("Deployment")
	serviceMonitorGVK  = monitoringv1.SchemeGroupVersion.WithKind(monitoringv1.ServiceMonitorsKind)
	vmServiceScrapeGVK = schema.GroupVersionKind{Group: "operator.victoriametrics.com", Version: "v1beta1", Kind: "VMServiceScrape"}
)

// buildMetrics returns the mariadb-operator's spec.metrics while a monitoring
// class bound to the Instance requires metrics, and nil otherwise, so the
// operator deploys no exporter. Scrape objects come from the class
// controllers, from the endpoints MonitoringSources publishes, so the
// operator's ServiceMonitor stays off.
func buildMetrics(c *controller.Context) (*mariadbv1alpha1.MariadbMetrics, error) {
	required, err := metricsExporterRequired(c)
	if err != nil || !required {
		return nil, err
	}

	spec, err := c.ProviderSpec()
	if err != nil {
		return nil, fmt.Errorf("get provider spec: %w", err)
	}
	image := controller.GetDefaultImage(spec, metricsExporterComponentType)
	if image == "" {
		return nil, fmt.Errorf("provider spec has no image for component type %q", metricsExporterComponentType)
	}

	return &mariadbv1alpha1.MariadbMetrics{
		Enabled: true,
		Exporter: mariadbv1alpha1.Exporter{
			Image: image,
			// Not c.PodLabels: the exporter is no component of the Instance.
			PodMetadata: &mariadbv1alpha1.Metadata{Labels: map[string]string{
				contract.ProviderLabel:   common.ProviderName,
				controller.InstanceLabel: c.Name(),
			}},
		},
		ServiceMonitor: mariadbv1alpha1.ServiceMonitor{Enabled: ptr.To(false)},
	}, nil
}

// metricsExporterRequired says whether the exporter runs this pass: when
// spec.monitoring.sources.metrics.policy is Always, when a bound class
// requires metrics or, while that is unresolved, when the live MariaDB
// already runs it (removing and re-adding it would flap the scrape for
// nothing). RequiredSources reports metrics Required under the Always policy.
func metricsExporterRequired(c *controller.Context) (bool, error) {
	// Without entries only the Always policy requires metrics: bindings of
	// removed entries are ignored, so RequiredSources would answer
	// NotRequired.
	in := c.Instance()
	if m := in.Spec.Monitoring; (m == nil || len(m.Destinations) == 0) &&
		in.GetMetricsSourcePolicy() != corev1alpha1.MonitoringSourcePolicyAlways {
		return false, nil
	}
	req, err := c.RequiredSources()
	if err != nil {
		return false, err
	}
	live, err := liveMariaDB(c)
	if err != nil {
		return false, err
	}
	return req.Metrics.Else(live.AreMetricsEnabled()), nil
}

// MonitoringSources implements controller.MonitoringSourcesProvider. The
// operator's mysqld-exporter is a single multi-target Deployment, so one
// endpoint is published per MariaDB pod: the exporter pods' /probe with the
// pod as target, which the class controllers turn into the instance label.
// Endpoints are published while the MariaDB runs the exporter: they select the
// exporter pods, so they yield no scrape target before the operator has
// started them, and they stay published through rolling restarts.
func (p *MariaDBProvider) MonitoringSources(c *controller.Context) (*corev1alpha1.MonitoringSources, error) {
	mdb, err := liveMariaDB(c)
	if err != nil {
		return nil, err
	}
	s := &corev1alpha1.MonitoringSources{}
	if mdb.UID == "" {
		return s, nil
	}

	selector := labels.NewLabelsBuilder().WithMariaDBSelectorLabels(mdb).Build()
	selector[controller.InstanceLabel] = c.Name()
	logTypes := []string{mariadbLogType}
	if auditLogsOnContainer(mdb.Spec.MyCnf) {
		logTypes = append(logTypes, auditLogType)
	}
	s.Logs = append(s.Logs, corev1alpha1.LogStream{
		Component:      common.ComponentEngine,
		Kind:           metricsKind,
		PodSelector:    selector,
		Container:      builder.MariadbContainerName,
		Types:          logTypes,
		Format:         corev1alpha1.LogFormatText,
		MultilineStart: `^\d{4}-\d{2}-\d{2}[ T]`,
	})

	if !mdb.AreMetricsEnabled() {
		return s, nil
	}

	selector = labels.NewLabelsBuilder().WithMetricsSelectorLabels(mdb.MetricsKey()).Build()
	selector[controller.InstanceLabel] = c.Name()
	service := mdb.InternalServiceKey().Name
	port := cmp.Or(mdb.Spec.Port, defaultMariaDBPort)
	for i := range int(mdb.Spec.Replicas) {
		target := fmt.Sprintf("%s:%d", statefulset.PodFQDNWithService(mdb.ObjectMeta, i, service), port)
		s.Metrics = append(s.Metrics, corev1alpha1.MetricsEndpoint{
			Component:   common.ComponentEngine,
			Kind:        metricsKind,
			PodSelector: selector,
			Port:        intstr.FromString(builder.MetricsPortName),
			Path:        metricsProbePath,
			Scheme:      "http",
			Params:      map[string][]string{"target": {target}},
		})
	}
	return s, nil
}

// auditLogsOnContainer reports whether the effective my.cnf sends server_audit
// records to the MariaDB container's stdout/stderr. Since server and audit
// records then share one stream, the provider classifies the whole stream as
// audit-sensitive.
func auditLogsOnContainer(myCnf *string) bool {
	if myCnf == nil {
		return false
	}
	options := map[string]string{}
	for line := range strings.SplitSeq(*myCnf, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		name = strings.ReplaceAll(strings.TrimSpace(strings.ToLower(name)), "-", "_")
		if !strings.HasPrefix(name, "server_audit_") {
			continue
		}
		if !ok {
			options[name] = "ON"
			continue
		}
		parts := strings.Fields(value)
		if len(parts) == 0 {
			options[name] = ""
			continue
		}
		options[name] = strings.Trim(parts[0], `"'`)
	}
	enabled := optionEnabled(options["server_audit_logging"])
	outputType := strings.ToLower(options["server_audit_output_type"])
	path := options["server_audit_file_path"]
	return enabled && (outputType == "" || outputType == "file") &&
		(path == "/proc/1/fd/1" || path == "/dev/stdout" || path == "/dev/fd/1" || path == "/proc/self/fd/1")
}

func optionEnabled(value string) bool {
	return value == "1" || strings.EqualFold(value, "on") ||
		strings.EqualFold(value, "true") || strings.EqualFold(value, "yes")
}

// SyncMetricsCleanup deletes what the mariadb-operator leaves behind: it
// stops reconciling the exporter Deployment and the ServiceMonitor once they
// are turned off, but never deletes them. It also deletes the VMServiceScrape
// earlier provider versions created. Each object is deleted only once the
// change is visible on the live MariaDB, so the operator does not recreate it
// from a stale spec; the MariaDB watch re-enqueues the Instance once it is.
func SyncMetricsCleanup(c *controller.Context) error {
	mdb, err := liveMariaDB(c)
	if err != nil || mdb.UID == "" {
		return err
	}
	name := mdb.MetricsKey().Name
	if !mdb.IsServiceMonitorEnabled() {
		if err := deleteControlled(c, serviceMonitorGVK, name, mdb); err != nil {
			return err
		}
	}
	if !mdb.AreMetricsEnabled() {
		if err := deleteControlled(c, deploymentGVK, name, mdb); err != nil {
			return err
		}
	}
	return deleteControlled(c, vmServiceScrapeGVK, name, c.Instance())
}

// deleteControlled deletes the named object when owner controls it. Objects
// it does not control are left alone, and a missing CRD means there is
// nothing to delete.
func deleteControlled(c *controller.Context, gvk schema.GroupVersionKind, name string, owner metav1.Object) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	if err := c.Get(obj, name); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("get %s %q: %w", gvk.Kind, name, err)
	}
	if !metav1.IsControlledBy(obj, owner) || obj.GetDeletionTimestamp() != nil {
		return nil
	}
	if err := c.Delete(obj); err != nil {
		return fmt.Errorf("delete %s %q: %w", gvk.Kind, name, err)
	}
	return nil
}

// liveMariaDB returns the MariaDB as it is now, empty before it exists.
func liveMariaDB(c *controller.Context) (*mariadbv1alpha1.MariaDB, error) {
	live := &mariadbv1alpha1.MariaDB{}
	if err := c.Get(live, c.Name()); err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get live MariaDB: %w", err)
	}
	return live, nil
}

var _ controller.MonitoringSourcesProvider = (*MariaDBProvider)(nil)
