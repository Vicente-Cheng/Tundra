#!/usr/bin/env bash
set -euo pipefail
chart=charts/tundra
helm lint --strict "$chart"
mkdir -p bin
helm package "$chart" -d bin
archive="bin/tundra-$(helm show chart "$chart" | awk '/^version:/ {print $2}').tgz"
helm template smoke "$archive" -n tundra-check --include-crds \
  --set-string controller.image=example.org/tundra:test \
  --set-string exporter.image=example.org/arcticwolf:test > bin/rendered.yaml
# envtest installs the CRD into an API server and exercises its schema.
kubeconform -strict -summary -kubernetes-version 1.37.0 \
  -skip CustomResourceDefinition bin/rendered.yaml
python3 - <<'PY'
import yaml
with open("bin/rendered.yaml") as f:
    objects = {item["kind"]: item for item in yaml.safe_load_all(f) if item}
assert objects["CustomResourceDefinition"]["metadata"]["name"] == "nfsexports.storage.polr.io"
assert "DaemonSet" not in objects
rules = objects["ClusterRole"]["rules"]

def verbs(resource):
    return {verb for rule in rules if "" in rule["apiGroups"] and resource in rule["resources"]
            for verb in rule["verbs"]}

assert verbs("persistentvolumeclaims") == {"get", "list", "watch", "create"}
assert verbs("pods") == {"get", "list", "watch"}
pod = objects["Deployment"]["spec"]["template"]["spec"]
manager = pod["containers"][0]
assert not any(arg.startswith("--standard-ha-namespace") for arg in manager["args"])
assert manager["image"] == "example.org/tundra:test"
env = {item["name"]: item["value"] for item in manager["env"]}
assert env["ARCTICWOLF_IMAGE"] == "example.org/arcticwolf:test"
assert "ARCTICWOLF_CLIENTS" not in env
for kind in ("Role", "ClusterRole"):
    binding = objects[kind + "Binding"]
    assert binding["roleRef"]["name"] == objects[kind]["metadata"]["name"]
    assert binding["subjects"][0]["namespace"] == "tundra-check"
    assert binding["subjects"][0]["name"] == pod["serviceAccountName"]
PY

helm template smoke "$archive" -n tundra-check --set controller.standardHA=true \
  --show-only templates/deployment.yaml | python3 -c '
import sys, yaml
args = yaml.safe_load(sys.stdin)["spec"]["template"]["spec"]["containers"][0]["args"]
assert "--leader-elect" in args and "--standard-ha-namespace=tundra-check" in args
'

helm template smoke "$archive" --set-json 'exporter.clients=["192.0.2.7","2001:db8::/64"]' |
  python3 -c '
import json, sys, yaml
manager = next(o for o in yaml.safe_load_all(sys.stdin) if o and o["kind"] == "Deployment")
env = manager["spec"]["template"]["spec"]["containers"][0]["env"]
value = next(item["value"] for item in env if item["name"] == "ARCTICWOLF_CLIENTS")
assert json.loads(value) == ["192.0.2.7", "2001:db8::/64"]
'

helm template smoke "$archive" -n tundra-check --set conntrack.enabled=true \
  --set-string conntrack.nodeSelector.pool=clients --set-string controller.image=example.org/tundra:test \
  --show-only templates/conntrack.yaml > bin/conntrack.yaml
kubeconform -strict -summary -kubernetes-version 1.37.0 bin/conntrack.yaml
python3 - <<'PY'
import yaml
with open("bin/conntrack.yaml") as f:
    objects = {item["kind"]: item for item in yaml.safe_load_all(f) if item}
pod = objects["DaemonSet"]["spec"]["template"]["spec"]
assert pod["hostNetwork"] and "volumes" not in pod
assert pod["nodeSelector"] == {"kubernetes.io/os": "linux", "pool": "clients"}
agent, = pod["containers"]
assert agent["image"] == "example.org/tundra:test"
assert agent["args"][0].startswith("--conntrack-agent=")
assert len(agent["args"]) == 1 and "Role" not in objects and "RoleBinding" not in objects
security = agent["securityContext"]
assert security["capabilities"] == {"drop": ["ALL"], "add": ["NET_ADMIN"]}
assert security["readOnlyRootFilesystem"] and not security["allowPrivilegeEscalation"]
assert not security.get("privileged")
role = objects["ClusterRole"]
binding = objects["ClusterRoleBinding"]
assert binding["roleRef"]["name"] == role["metadata"]["name"]
assert binding["subjects"][0]["namespace"] == "tundra-check"
assert binding["subjects"][0]["name"] == pod["serviceAccountName"] == objects["ServiceAccount"]["metadata"]["name"]
assert role["rules"] == [
    {"apiGroups": ["storage.polr.io"], "resources": ["nfsexports"], "verbs": ["list", "watch"]},
    {"apiGroups": [""], "resources": ["services"], "verbs": ["list", "watch"]},
]
PY

callbacks=(--set conntrack.callbackSNAT.enabled=true)
for options in "" "conntrack.enabled=true" "conntrack.enabled=true,conntrack.callbackSNAT.ingressInterface=br0"; do
  if helm template smoke "$archive" "${callbacks[@]}" --set "$options" >/dev/null 2>&1; then
    echo "Accepted incomplete callback SNAT configuration" >&2
    exit 1
  fi
done
helm template smoke "$archive" -n tundra-check "${callbacks[@]}" --set conntrack.enabled=true \
  --set-string conntrack.callbackSNAT.ingressInterface=br0 \
  --set-json 'conntrack.callbackSNAT.namespaces=["one","two"]' \
  --show-only templates/conntrack.yaml > bin/callback.yaml
kubeconform -strict -summary -kubernetes-version 1.37.0 bin/callback.yaml
python3 - <<'PY'
import yaml
with open("bin/callback.yaml") as f:
    objects = list(yaml.safe_load_all(f))
ds, = (o for o in objects if o["kind"] == "DaemonSet")
agent, = ds["spec"]["template"]["spec"]["containers"]
assert agent["args"][1:] == ["--callback-interface=br0", "--callback-node-ip=$(NODE_IP)",
                             "--callback-namespaces=one,two"]
assert agent["env"][0]["valueFrom"]["fieldRef"]["fieldPath"] == "status.hostIP"
for kind in ("Role", "RoleBinding"):
    assert [o["metadata"]["namespace"] for o in objects if o["kind"] == kind] == ["one", "two"]
for role in (o for o in objects if o["kind"] == "Role"):
    assert role["rules"] == [
        {"apiGroups": ["discovery.k8s.io"], "resources": ["endpointslices"], "verbs": ["list", "watch"]},
        {"apiGroups": [""], "resources": ["pods"], "verbs": ["list"]},
    ]
PY

# The packaged chart grants a single heartbeat permission per enrolled export.
uid1=11111111-2222-3333-4444-555555555555
uid2=22222222-2222-3333-4444-555555555555
export1="{\"namespace\":\"one\",\"exportUID\":\"$uid1\"}"
export2="{\"namespace\":\"two\",\"exportUID\":\"$uid2\"}"
reject_heartbeat() {
  if helm template smoke "$archive" -n tundra-check --set "controller.standardHA=$1" \
    --set-json "heartbeat.exports=$2" >/dev/null 2>&1; then
    echo "Accepted unsafe heartbeat configuration $2" >&2
    exit 1
  fi
}
reject_heartbeat false "[$export1]"
reject_heartbeat true "[$export1,$export1]"
reject_heartbeat true "[${export1/one/Bad_Name}]"
reject_heartbeat true '[{"namespace":"one","exportUID":"*"}]'
reject_heartbeat true '[{}]'
helm template smoke "$archive" -n tundra-check --set controller.standardHA=true \
  --set-string controller.image=example.org/tundra:test --set controller.imagePullPolicy=Never \
  --set-json "heartbeat.exports=[$export1,$export2]" --show-only templates/heartbeat.yaml > bin/heartbeat.yaml
kubeconform -strict -summary -kubernetes-version 1.37.0 bin/heartbeat.yaml
python3 - "$uid1" "$uid2" <<'PY'
import sys, yaml
with open("bin/rendered.yaml") as f:
    assert not any(o["metadata"]["name"].startswith("tundra-heartbeat-") for o in yaml.safe_load_all(f) if o)
with open("bin/heartbeat.yaml") as f:
    objects = [o for o in yaml.safe_load_all(f) if o]
assert len(objects) == 8
for namespace, uid in zip(("one", "two"), sys.argv[1:]):
    name = "tundra-heartbeat-" + uid
    resources = {obj["kind"]: obj for obj in objects if obj["metadata"]["name"] == name}
    for kind, obj in resources.items():
        assert obj["metadata"]["namespace"] == (namespace if kind == "ServiceAccount" else "tundra-check")
    assert resources["ServiceAccount"]["automountServiceAccountToken"] is False
    assert resources["Role"]["rules"] == [{"apiGroups": ["coordination.k8s.io"], "resources": ["leases"],
        "verbs": ["patch"], "resourceNames": ["tundra-ha-" + uid]}]
    assert resources["RoleBinding"]["roleRef"] == {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": name}
    assert resources["RoleBinding"]["subjects"] == [{"kind": "ServiceAccount", "name": name, "namespace": namespace}]
    assert resources["ConfigMap"]["data"] == {"exportUID": uid, "writerNamespace": namespace,
        "image": "example.org/tundra:test", "imagePullPolicy": "Never"}
PY
