# MariaDB operations runbook

These procedures are for incident and maintenance work against a provider-managed
MariaDB. Prefer the `Instance` API for normal changes. The lower-level
`MariaDB` CR is the upstream operator's escape hatch when the OpenEverest
contract does not yet expose a control.

Unless noted otherwise, set:

```bash
NS=<namespace>
NAME=<instance-name>
```

Before a disruptive procedure, record the current state:

```bash
kubectl -n "$NS" get instance "$NAME" -o yaml
kubectl -n "$NS" get mariadb "$NAME" -o yaml
kubectl -n "$NS" get pods -l app.kubernetes.io/instance="$NAME" -o wide
kubectl -n "$NS" get pvc -o wide
```

Do not use a procedure below to recover around a still-running healthy source
without first taking or validating a Backup.

## Recover a Galera cluster after every node is down

The operator first tries to recover Galera automatically. Do not start by
forcing a pod: the wrong sequence number can lose acknowledged writes.

1. Wait for recovery jobs to populate the recovered sequence numbers:

   ```bash
   kubectl -n "$NS" get mariadb "$NAME" \
     -o jsonpath='{.status.galeraRecovery}' | jq
   ```

2. If the cluster does not bootstrap, choose the pod with the highest
   `.status.galeraRecovery.recovered[].seqno`. All candidate UUIDs should
   identify the same cluster:

   ```bash
   BOOTSTRAP=$(kubectl -n "$NS" get mariadb "$NAME" -o json |
     jq -r '.status.galeraRecovery.recovered // {} |
       to_entries | sort_by(.value.seqno) | last.key // empty')
   test -n "$BOOTSTRAP"
   echo "$BOOTSTRAP"
   ```

3. Force that pod only when the recovered positions are valid and the operator
   has not selected a bootstrap node:

   ```bash
   kubectl -n "$NS" patch mariadb "$NAME" --type=merge \
     -p "{\"spec\":{\"galera\":{\"recovery\":{\"forceClusterBootstrapInPod\":\"$BOOTSTRAP\"}}}}"
   ```

4. Watch the cluster return:

   ```bash
   kubectl -n "$NS" get mariadb "$NAME" -w
   kubectl -n "$NS" get pods -l app.kubernetes.io/instance="$NAME" -w
   kubectl -n "$NS" get instance "$NAME" -w
   ```

5. **Immediately unset the override** after the Instance is Ready:

   ```bash
   kubectl -n "$NS" patch mariadb "$NAME" --type=merge \
     -p '{"spec":{"galera":{"recovery":{"forceClusterBootstrapInPod":null}}}}'
   ```

6. Validate a representative transaction on every pod and reconcile it with
   the last acknowledged application write before returning traffic.

If every PVC is a fresh data directory and every recovered sequence is `-1`,
there is no Galera source to preserve. Select a deliberate bootstrap pod as an
exceptional rebuild step, restore from Backup if possible, and follow the
cleanup above. The force field must never remain as a standing configuration.

## Perform a planned replication switchover

Use a planned switchover before node maintenance instead of deleting the
current primary. Choose an existing replica ordinal (`0` through
`spec.replicas - 1`):

```bash
kubectl -n "$NS" get mariadb "$NAME" -o jsonpath='{.status.currentPrimary}'
TARGET_INDEX=1
kubectl -n "$NS" patch mariadb "$NAME" --type=merge \
  -p "{\"spec\":{\"replication\":{\"primary\":{\"podIndex\":$TARGET_INDEX}}}}"
```

Wait until the selected pod is the current primary and the Instance is Ready:

```bash
kubectl -n "$NS" get mariadb "$NAME" -o jsonpath='{.status.currentPrimary}'
kubectl -n "$NS" get instance "$NAME"
```

Then remove the pin so a later failure can promote a replica automatically:

```bash
kubectl -n "$NS" patch mariadb "$NAME" --type=merge \
  -p '{"spec":{"replication":{"primary":{"podIndex":null}}}}'
```

The old primary should rejoin with `@@read_only = 1`. Verify a write through the
published connection Secret and read it back from each replica before draining
or deleting a node.

## Pause operator reconciliation

Suspend the upstream operator before a manual low-level repair:

```bash
kubectl -n "$NS" patch mariadb "$NAME" --type=merge \
  -p '{"spec":{"suspend":true}}'
```

The provider does not own or overwrite the `suspend` field. The `Instance` can
continue reporting the last observed operator state, so use the `MariaDB`
conditions and pods—not only the `Instance`—while suspended.

After the repair:

1. Verify the manual change is compatible with the Instance parameters.
2. Resume reconciliation:

   ```bash
   kubectl -n "$NS" patch mariadb "$NAME" --type=merge \
     -p '{"spec":{"suspend":false}}'
   ```

3. Watch both `MariaDB` and `Instance` become Ready.
4. Revert any temporary manual change that the provider owns; otherwise the
   next reconciliation will correctly restore the declared state.

Do not leave an Instance suspended. If a repair needs to last longer, record
the reason and owner operationally.

## Restore from a Backup

First identify a successful Backup:

```bash
kubectl -n "$NS" get backups
kubectl -n "$NS" get backup <backup-name> -o yaml
```

### Logical backup: in-place restore

An in-place restore is supported only for a logical Backup taken from the same
Instance:

```yaml
apiVersion: backup.openeverest.io/v1alpha1
kind: Restore
metadata:
  name: restore-my-instance
  namespace: <namespace>
spec:
  instanceRef:
    name: <instance-name>
  dataSource:
    type: Backup
    backup:
      backupRef:
        name: <backup-name>
```

Watch `status.state` reach `Succeeded`, then validate application data and
credentials. This overwrites the database state and can replace accounts, so do
not use it for a Backup taken from another Instance.

### Physical backup: seed a new Instance

Physical backups cannot be restored in place. Create a new `Instance` with
`spec.dataSource.type: Backup` and the existing Backup name. Do not point it at
the source while the source is still writing unless the application is designed
for a snapshot restore.

After `DataSourceReady=True`, compare row counts and application invariants,
then switch traffic explicitly. Retain the source until the new Instance passes
the recovery check.

### Point-in-time recovery

Use a new replication `Instance` with `spec.dataSource.type: PointInTime`.
Check:

```bash
kubectl -n "$NS" get instance <source-instance> \
  -o jsonpath='{.status.backup.storages}' | jq
```

Choose a target no later than `latestRestorableTime`. The source Instance
and its PITR stream may be gone if imported Backups make the stream available;
in that case, keep the source namespace and storage name unchanged so the
provider can resolve the stream unambiguously.

## Verification before returning traffic

For every incident procedure:

1. All expected pods are Ready and `Instance` conditions `Ready` and
   `Available` are `True`.
2. A write through the published connection Secret succeeds.
3. The expected schema/data is visible on every member.
4. Scheduled backups are succeeding and the PITR window advances, where
   enabled.
5. Monitoring has no active primary, replication, Galera or disk-pressure
   alerts.
