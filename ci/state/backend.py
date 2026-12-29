"""Render standalone ArcticWolf writers and CSI mounts for the E58 lab."""

import base64
from pathlib import Path
import re

import yaml

import mitigation

STATE = "nlm-state"
BACKENDS = ("pvc", "secret")
CASES = ("delete", "kill", "planned", "power", "partition", *mitigation.CASES)


def access(namespace):
    # The server updates one pre-created Secret. The handle key stays separate.
    rbac = "rbac.authorization.k8s.io"
    meta = {"name": STATE}
    return [
        dict(apiVersion="v1", kind="Secret", metadata=meta, type="Opaque"),
        dict(apiVersion="v1", kind="ServiceAccount", metadata=meta),
        dict(apiVersion=rbac + "/v1", kind="Role", metadata=meta,
             rules=[dict(apiGroups=[""], resources=["secrets"], resourceNames=[STATE], verbs=["get", "update"])]),
        dict(apiVersion=rbac + "/v1", kind="RoleBinding", metadata=meta,
             roleRef=dict(apiGroup=rbac, kind="Role", name=STATE),
             subjects=[dict(kind="ServiceAccount", name=STATE, namespace=namespace)]),
    ]


def resources(namespace, ip, backend, image):
    if backend not in BACKENDS or not re.fullmatch(r"ghcr.io/polrstorage/arcticwolf@sha256:[0-9a-f]{64}", image):
        raise ValueError("expected a known state backend and a pinned ArcticWolf image")
    raw = Path("ci/nlm/export.yaml").read_text().replace("CLUSTER_IP", ip).replace("VOLUME_ID", "e58-" + namespace)
    config, deployment, pv, claim = yaml.safe_load_all(raw)
    pv["spec"]["claimRef"]["namespace"] = namespace
    template = deployment["spec"]["template"]
    spec = template["spec"]
    server, = spec["containers"]
    server["image"] = image
    # Install the lab source preservation rules before any restart notification.
    spec.update(restartPolicy="Never", terminationGracePeriodSeconds=45,
                initContainers=[dict(name="routing", image=image, command=["sleep", "5"])])
    if backend == "secret":
        key = 'state_dir = "/var/lib/arcticwolf"'
        toml = config["data"]["config.toml"]
        if toml.count(key) != 1:
            raise ValueError("unexpected state_dir template")
        config["data"]["config.toml"] = toml.replace(key, f'state_secret = "{STATE}"')
        spec.update(serviceAccountName=STATE, automountServiceAccountToken=True)
        spec["volumes"] = [v for v in spec["volumes"] if v["name"] != "state"]
        server["volumeMounts"] = [v for v in server["volumeMounts"] if v["name"] != "state"]
        # Route API calls through the same private bridge as the guest agent.
        server["env"] = [dict(name="KUBERNETES_SERVICE_HOST", value="192.168.241.1"),
                         dict(name="KUBERNETES_SERVICE_PORT", value="6443")]
    return config, pv, claim, dict(apiVersion="v1", kind="Pod", **template)


def ownership(secret):
    data = secret["data"]
    holder = base64.b64decode(data["holder"], validate=True).decode().strip()
    match = re.fullmatch(r"(held|given back) ([0-9a-f]{32})", holder)
    if not match or not data.get("state") or any(k.startswith("damaged-") for k in data):
        raise ValueError("invalid recovery Secret")
    return secret["metadata"]["uid"], *match.groups()


def recovery(report, start, offline, launch):
    # The holder shares the runner's monotonic clock. Ignore writes completed
    # by A while it was draining and demand a fresh sample after replacement.
    stamps = report["verified_ns"]
    if not (len(stamps) == report["samples"] + 1 and stamps[0] < start <= offline <= launch
            and all(a < b for a, b in zip(stamps, stamps[1:]))):
        raise ValueError("invalid sampler timeline")
    for before, after in zip(stamps, stamps[1:]):
        if after >= offline:
            if after < launch:
                raise ValueError("verified I/O without a writer")
            return dict(first_ms=(after - start) / 1e6, gap_ms=(after - before) / 1e6)
    raise ValueError("missing recovered I/O")
