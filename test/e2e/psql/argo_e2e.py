# Copyright (c) 2026 Oracle and/or its affiliates
# Licensed under the Apache License, Version 2.0.
"""Run Argo checks against the isolated PostgreSQL adoption fixture."""

import json
import os
import subprocess

from adoption import MR, build, exercise
from fixture import ROOT, disposable, run, wait

WORKFLOW = ROOT / "argo/workflows/psql-adoption.yaml"
INSTALL = "https://github.com/argoproj/argo-workflows/releases/download/v3.7.6/install.yaml"


def install(f):
    if archive := os.getenv("ARGO_IMAGES"):
        with open(archive, "rb") as images:
            subprocess.run(["docker", "exec", "-i", f.name + "-control-plane", "ctr", "-n",
                            "k8s.io", "images", "import", "-"], stdin=images, check=True, timeout=180)
    f.kubectl("create", "namespace", "argo")
    f.kubectl("-n", "argo", "apply", "--server-side", "-f", os.getenv("ARGO_INSTALL", INSTALL))
    f.kubectl("-n", "argo", "rollout", "status", "deployment/workflow-controller", "--timeout=150s")
    f.kubectl("apply", "-f", ROOT / "argo/setup/workflow-serviceaccount.yaml")
    for role, resource, verbs in (("executor", "workflowtaskresults.argoproj.io", "create,patch"),
                                  ("observer", MR, "get")):
        f.kubectl("create", "role", role, "--resource", resource, "--verb", verbs)
        f.kubectl("create", "rolebinding", role, "--role", role, "--serviceaccount=default:argo-workflow")


def test(f):
    # ARGO_SERVER takes precedence over a private kubeconfig, even with an explicit context.
    env = {k: v for k, v in os.environ.items() if not k.startswith("ARGO_")}

    def argo(*args):
        return run("argo", "--kubeconfig", f.tmp / "kubeconfig", "--context", "kind-" + f.name,
                   "-n", "default", *args, env=env)

    def reached(name, phase):
        status = json.loads(f.kubectl("get", "workflow", "psql-adoption", "-o", "json")).get("status", {})
        if status.get("phase") in ("Failed", "Error"):
            raise RuntimeError(argo("get", "psql-adoption"))
        return any(n["displayName"] == name and n["phase"] == phase for n in status.get("nodes", {}).values())

    def checkpoint(step):
        wait(step, lambda: reached("before-" + step, "Running"))
        argo("resume", "psql-adoption")
        wait(step, lambda: reached(step, "Succeeded"))
        print("PASS Argo", step)

    argo("submit", WORKFLOW, "-p", "database=" + f.db)
    try:
        exercise(f, checkpoint)
        wait("final TLS checks", lambda: reached("verify-preservation", "Running"))
        argo("resume", "psql-adoption")
        wait("workflow success", lambda: reached("psql-adoption", "Succeeded"))
    finally:
        print(argo("get", "psql-adoption"))


if __name__ == "__main__":
    with disposable() as fixture:
        install(fixture)
        build(fixture.tmp)
        fixture.provision()
        test(fixture)
