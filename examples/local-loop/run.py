#!/usr/bin/env python3
"""Run one local checklist document through the factory and collect its evidence."""
import argparse
import base64
import hashlib
import json
import os
import secrets
import subprocess
import sys
import time
import uuid
from pathlib import Path

from broker import configured_repo, generate
from worker import read_spec

HERE = Path(__file__).resolve().parent
NS = "factory-example"
DB = "software_factory_example"
CTX = os.getenv("KUBE_CONTEXT", "rancher-desktop")


def kube(*args, data=None, quiet=False):
    p = subprocess.run(["kubectl", "--context", CTX, "-n", NS, *args], input=data,
                       text=True, stdout=subprocess.PIPE, check=True)
    if not quiet and p.stdout.strip():
        print(p.stdout.strip(), flush=True)
    return p.stdout.strip()


def apply(obj):
    kube("apply", "--server-side", "-f", "-", data=json.dumps(obj), quiet=True)


def secret(name, values):
    apply({"apiVersion": "v1", "kind": "Secret", "metadata": {"name": name},
           "immutable": True, "data": {k: base64.b64encode(v.encode()).decode()
                                      for k, v in values.items()}})


def sql(statement):
    return kube("exec", "-i", "deploy/loop-postgres", "--", "psql", "-XqAt",
                "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", DB,
                data=statement, quiet=True)


def setup():
    existing = kube("get", "namespace", NS, "--ignore-not-found", "-o", "json", quiet=True)
    if existing and json.loads(existing)["metadata"]["labels"].get("factory-example") != "local-loop":
        raise RuntimeError("Namespace is already owned by another project")
    apply({"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": NS, "labels": {
        "factory-example": "local-loop", "pod-security.kubernetes.io/enforce": "restricted"}}})
    if not kube("get", "secret", "loop-db", "--ignore-not-found", "-o", "name", quiet=True):
        password = secrets.token_hex(32)
        secret("loop-db", {"password": password, "url": f"postgres://postgres:{password}@loop-postgres/{DB}?sslmode=disable"})
    kube("apply", "-f", str(HERE / "platform.yaml"))
    endpoints = json.loads(kube("get", "-n", "default", "endpoints", "kubernetes", "-o", "json", quiet=True))
    api_rules = []
    for subset in endpoints["subsets"]:
        for addr in subset["addresses"]:
            ip = addr["ip"]
            api_rules.append({"to": [{"ipBlock": {"cidr": ip + ("/128" if ":" in ip else "/32")}}],
                              "ports": [{"port": x["port"], "protocol": "TCP"} for x in subset["ports"]]})
    apply({"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
           "metadata": {"name": "loop-controller-api"}, "spec": {
               "podSelector": {"matchLabels": {"app": "loop-controller"}}, "egress": api_rules}})
    kube("rollout", "status", "deployment/loop-postgres", "--timeout=150s")
    sql((HERE / "handoff.sql").read_text())


def var(name, value):
    return {"name": name, "value": value}


def start(uid, spec, repo):
    role = "loop_" + uid.replace("-", "")
    password = secrets.token_hex(32)
    sql(f"""BEGIN;
      CREATE ROLE {role} LOGIN PASSWORD '{password}';
      GRANT CONNECT ON DATABASE {DB} TO {role};
      GRANT USAGE ON SCHEMA public TO {role};
      GRANT SELECT, INSERT(run_id,spec_sha256,html), UPDATE(browser_verified) ON example_builds TO {role};
      GRANT SELECT, UPDATE(state) ON example_model TO {role};
      INSERT INTO example_model(run_id,state) VALUES('{uid}','pending');
      COMMIT;""")
    secret("loop-worker-db-" + uid, {"url": f"postgres://{role}:{password}@loop-postgres/{DB}?sslmode=disable"})
    secret("loop-browser-" + uid, {"token": secrets.token_urlsafe(32)})
    apply({"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "loop-spec-" + uid},
           "immutable": True, "data": {"SPEC.md": spec}})
    apply({"apiVersion": "batch/v1", "kind": "Job", "metadata": {"name": "loop-" + uid},
           "spec": {"backoffLimit": 0, "activeDeadlineSeconds": 540, "template": {
               "metadata": {"labels": {"app": "loop-controller", "loop-run": uid}},
               "spec": {"serviceAccountName": "loop-controller", "restartPolicy": "Never",
                        "securityContext": {"runAsNonRoot": True, "runAsUser": 10001,
                                            "seccompProfile": {"type": "RuntimeDefault"}},
                        "containers": [{"name": "controller", "image": "sf-loop-controller:local",
                                        "imagePullPolicy": "Never", "securityContext": {
                                            "readOnlyRootFilesystem": True, "allowPrivilegeEscalation": False,
                                            "capabilities": {"drop": ["ALL"]}},
                                        "env": [var("RUN_ID", uid), var("POD_NAMESPACE", NS),
                                                var("WORKER_IMAGE", "sf-loop-worker:local"),
                                                var("EXAMPLE_GITHUB_REPO", repo),
                                                {"name": "DATABASE_URL", "valueFrom": {"secretKeyRef": {
                                                    "name": "loop-db", "key": "url"}}}]}]}}}})


def run(spec, output, repo):
    uid = str(uuid.uuid4())
    broker_evidence = {}
    print(f"Starting {uid}", flush=True)
    start(uid, spec, repo)
    deadline = time.monotonic() + 550
    while time.monotonic() < deadline:
        if sql(f"SELECT state FROM example_model WHERE run_id='{uid}';") == "requested":
            print("Builder requested model generation and private repository metadata", flush=True)
            try:
                html, verified_repo, broker_evidence = generate(spec, repo)
                encoded = base64.b64encode(html.encode()).decode()
                sql(f"""UPDATE example_model SET html=convert_from(decode('{encoded}','base64'),'UTF8'),
                            github_repo='{verified_repo}',state='ready' WHERE run_id='{uid}' AND state='requested';""")
            except Exception:
                sql(f"UPDATE example_model SET state='failed' WHERE run_id='{uid}';")
                raise
        status = json.loads(kube("get", "job", "loop-" + uid, "-o", "json", quiet=True))["status"]
        if status.get("failed"):
            kube("logs", "job/loop-" + uid)
            raise RuntimeError(f"Controller failed for {uid}")
        if status.get("succeeded"):
            break
        time.sleep(2)
    else:
        raise TimeoutError(uid)
    raw = sql(f"""SELECT json_build_object('html',html,'spec_sha256',spec_sha256,
              'verified',browser_verified) FROM example_builds WHERE run_id='{uid}';""")
    row = json.loads(raw)
    if not row["verified"] or row["spec_sha256"] != hashlib.sha256(spec.encode()).hexdigest():
        raise RuntimeError("Incomplete browser or document evidence")
    folder = output / uid
    folder.mkdir(parents=True)
    (folder / "index.html").write_text(row["html"])
    (folder / "SPEC.md").write_text(spec)
    pods = json.loads(kube("get", "pods", "-l", "loop-run=" + uid, "-o", "json", quiet=True))
    logs = {}
    for pod in pods["items"]:
        name = pod["metadata"]["name"]
        logs[name] = kube("logs", name, quiet=True)
    (folder / "evidence.json").write_text(json.dumps({"run_id": uid, "context": CTX,
        "spec_sha256": row["spec_sha256"], "artifact_sha256": hashlib.sha256(row["html"].encode()).hexdigest(),
        "broker": broker_evidence, "logs": logs}, indent=2) + "\n")
    print(f"Browser verified {folder / 'index.html'}", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--spec", type=Path, default=HERE / "SPEC.md")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--runs", type=int, default=1)
    args = parser.parse_args()
    if args.runs < 1:
        parser.error("--runs must be positive")
    spec = args.spec.read_text()
    if len(spec.encode()) > 65536:
        parser.error("document exceeds 64 KiB")
    read_spec(spec)
    repo = configured_repo()
    setup()
    for _ in range(args.runs):
        run(spec, args.output.resolve(), repo)
