# Upgrade or uninstall

## From v0.3.0-rc2

The [v0.3.0 chart](v0.3.0.md) changes the exporter image to ArcticWolf
v0.1.0. Schedule a maintenance window. Expect I/O pauses even when the
server stays on the same node. Keep the original NFSExport, Service,
signing Secret, source PVC and any recovery PVC. Avoid a node move or
locking mode change during this upgrade.

1. Record the current endpoint, claim UIDs and handle key digest for each
   export. Back up the data and check that both volumes can mount on the
   original node. For locking exports, [check callbacks](locking.md#nfsv3-locking).
2. Follow the [CRD and Helm procedure](#upgrade-to-a-locking-capable-release)
   below. Restore reviewed client restrictions and other required custom
   settings with `-f`. Leave the optional conntrack agent off for this upgrade.
3. Check each exporter after the controller rollout. Helm does not wait
   for the individual exporters. Compare the image with the release notes
   and the identity fields with the values recorded before the upgrade.
   Set `EXPECTED` to the full ArcticWolf digest reference in the target
   release notes. Wait for the new Pod template before checking the rollout.

```sh
NS=analytics
EXPORT=reports
ID=$(kubectl -n "$NS" get nfsexport "$EXPORT" -o jsonpath='{.metadata.uid}')
kubectl -n "$NS" wait "deployment/nfs-${ID:?Missing export UID}" --timeout=3m \
  --for="jsonpath={.spec.template.spec.containers[0].image}=${EXPECTED:?Set the ArcticWolf image}"
kubectl -n "$NS" rollout status "deployment/nfs-$ID" --timeout=3m
kubectl -n "$NS" get "deployment/nfs-$ID" -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'
kubectl -n "$NS" get nfsexport "$EXPORT" -o yaml
```

For locking exports, inspect `kubectl -n "$NS" logs "deployment/nfs-$ID" -c arcticwolf`
after grace. Confirm the expected clients received notification, held
locks were reclaimed and none were refused. Check real client I/O and peer
exclusion before resuming writers. A Ready condition alone cannot establish
lock recovery. If recovery fails, keep writers stopped and investigate the
[recovery requirements](locking.md) before remounting.

## Upgrade to a locking-capable release

Helm installs CRDs on the first install and skips them on upgrade. Apply
the CRD from the same chart version before upgrading the controller. An
export created with v0.2 keeps `nfsvers=3,tcp,nolock` and needs no recovery
storage until you explicitly enable locking. Review any staged requests
with `locking.enabled: true` before upgrading a development build.

Review custom values, especially client restrictions and old image
overrides. Use the new chart's paired images. Avoid `--reuse-values`,
which can carry forward older image defaults. If you supply a new values
file, include every site-specific setting you need. The published client
default `["*"]` allows all reachable clients using reserved ports.
The command below assumes chart defaults. Add `-f reviewed-values.yaml`
to `helm upgrade` if your cluster needs custom settings.

```sh
CHART=oci://ghcr.io/vicente-cheng/charts/tundra
VERSION=0.3.0  # Confirm the target version is published first
helm get values tundra -n tundra-system
kubectl get nfsexports -A
helm show crds "$CHART" --version "$VERSION" | kubectl apply -f -
kubectl explain nfsexport.spec.locking
helm upgrade tundra "$CHART" --version "$VERSION" -n tundra-system --wait
kubectl -n tundra-system rollout status deployment/tundra
kubectl get nfsexports -A
```

On the first `kubectl apply`, a warning about adding the missing
last-applied annotation is expected for a Helm-installed CRD. For a
source installation, use `kubectl apply -f charts/tundra/crds/` and
repeat the local chart installation with the desired image references.
If another tool manages your CRDs, update the schema through that tool.

## Change locking mode or roll back

Before changing modes, stop all writers and unmount every consumer.
For CSI, [remove the static binding](../examples/nfs-csi/README.md#cleanup-and-changes)
while keeping the NFSExport and its source PVC. Check the
[locking prerequisites](locking.md#nfsv3-locking) before enabling NLM.

```sh
NS=analytics
EXPORT=reports
kubectl -n "$NS" patch nfsexport "$EXPORT" --type=merge -p '{"spec":{"locking":{"enabled":true}}}'
GEN=$(kubectl -n "$NS" get nfsexport "$EXPORT" -o jsonpath='{.metadata.generation}')
kubectl -n "$NS" wait --for="jsonpath={.status.observedGeneration}=$GEN" "nfsexport/$EXPORT" --timeout=3m
kubectl -n "$NS" wait --for=condition=Ready "nfsexport/$EXPORT" --timeout=3m
kubectl -n "$NS" get nfsexport "$EXPORT" -o jsonpath='{.status.endpoint}{"\n"}{.status.statePVCName}{"\n"}'
```

Expect `nfsvers=3,tcp` and a state PVC name. Regenerate the CSI manifest
or mount with the new options before restarting clients. To return to
`nolock`, drain again, repeat the patch with `false` and verify that
`nolock` returns. Tundra retains the state PVC.

Before rolling back to a pre-NLM controller, disable locking on every
export and keep clients drained until rollback completes. Helm rollback
leaves the upgraded CRD in place. Keep the recovery claims and signing
Secrets. Deleting the CRD deletes all NFSExport objects.

## Uninstall

Uninstalling the controller leaves the CRD, existing NFSExport resources, and
exporters in place. To stop sharing the [example PVC](../README.md#export-an-existing-pvc),
first [remove CSI consumers](../examples/nfs-csi/README.md#cleanup-and-changes)
and run `sudo umount /mnt/nfsexport-test` on each direct Linux client.
Set `NS` and `CLAIM` to the source namespace and claim. Skip the delete
command if you already removed the export during the quick start.

```sh
NS=analytics
CLAIM=reports-data
kubectl -n "$NS" delete nfsexport reports
kubectl -n "$NS" get pvc "$CLAIM"
helm uninstall tundra -n tundra-system
```
