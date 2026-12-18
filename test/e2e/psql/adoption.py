# Copyright (c) 2026 Oracle and/or its affiliates
# Licensed under the Apache License, Version 2.0.
"""Run the opt-in PostgreSQL adoption scenarios described in docs/quickstart.md."""

import base64
import hashlib
import json
import os
import subprocess
from contextlib import contextmanager

import pg8000.dbapi

from fixture import ADMIN, ROOT, disposable, password, run, stop, wait

MR = "psqldbsystems.psql.oci.m.upbound.io"
POLICIES = ["Observe", "Update"]

# Only the test binary can inject a denial or exit between the HTTP response
# and the Kubernetes status patch. Record token digests, never credentials.
HOOK = r'''
    var response *http.Response
    var err error
    if os.Getenv("E2E_RESET") == "deny" {
        response = &http.Response{Request: req, StatusCode: 403, Status: "403 Forbidden", Header: http.Header{"Content-Type": {"application/json"}},
            Body: io.NopCloser(strings.NewReader(`{"code":"NotAuthorized","message":"E2E reset denied"}`))}
    } else {
        response, err = d.upstream.Do(req)
    }
    if err == nil && (response.StatusCode == http.StatusAccepted || response.StatusCode == http.StatusBadRequest) {
        token := req.Header.Get("opc-retry-token")
        if token == "" { panic("missing retry token") }
        f, e := os.OpenFile(os.Getenv("E2E_TRACE"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
        if e != nil { panic(e) }
        if _, e = fmt.Fprintf(f, "%x\n", sha256.Sum256([]byte(token))); e != nil { panic(e) }
        if e = f.Close(); e != nil { panic(e) }
        if os.Getenv("E2E_RESET") == "crash" && response.StatusCode == http.StatusAccepted { os.Exit(86) }
    }
'''


def build(tmp):
    src = ROOT / "internal/psql/reset_retry.go"
    code = src.read_text()
    anchor = "response, err := d.upstream.Do(req)"
    if code.count(anchor) != 1:
        raise RuntimeError("Update the E2E hook for the reset dispatcher")
    # A stale Kubernetes error alone cannot prove that the restarted provider reconciled.
    guard = "if err := attempt.rejection(); err != nil {"
    check(code.count(guard) == 1, "Update the E2E rejection hook")
    code = code.replace(guard, guard + """
        if os.Getenv("E2E_RESET") == "retry" {
            if e := os.WriteFile(os.Getenv("E2E_TRACE")+".blocked", []byte("blocked"), 0600); e != nil { panic(e) }
        }""")
    overlay = tmp / "overlay.json"
    patched = tmp / "reset_retry.go"
    patched.write_text(code.replace('"bytes"', '"bytes"; "os"; "crypto/sha256"').replace(anchor, HOOK))
    overlay.write_text(json.dumps({"Replace": {str(src): str(patched)}}))
    for name, flags in (("provider", []), ("instrumented", ["-overlay=" + str(overlay)])):
        run("go", "build", *flags, "-o", tmp / name, "./cmd/provider/psql", timeout=900)


@contextmanager
def controller(f, mode="normal"):
    binary = f.tmp / ("provider" if mode == "normal" else "instrumented")
    env = dict(os.environ, KUBECONFIG=str(f.tmp / "kubeconfig"), E2E_RESET=mode,
               E2E_TRACE=str(f.tmp / "trace"))
    with (f.tmp / "controller.log").open("a") as log:
        proc = subprocess.Popen([binary, "--poll", "5s", "--sync", "30s", "--metrics-bind-address",
                                 "0", "--provider-version", "psql-adoption-e2e"],
                                env=env, stdout=log, stderr=log)
        try:
            yield proc
            if mode != "crash" and proc.poll() is not None:
                raise RuntimeError(f"Controller exited with {proc.returncode}")
        finally:
            stop(proc)


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def settings(f):
    db = f.database()
    check(db["id"] == f.db and db["lifecycle-state"] == "ACTIVE", "Database replaced or unavailable")
    # Compare the whole GET response except the service's update timestamp.
    db.pop("time-updated", None)
    return db


def verify(f, baseline, current, rejected=None):
    actual = settings(f)
    changed = sorted(k for k in actual.keys() | baseline.keys() if actual.get(k) != baseline.get(k))
    check(not changed, f"Unexpected database changes: {changed}")
    f.sql(current)
    if rejected:
        try:
            f.sql(rejected)
        except pg8000.dbapi.DatabaseError as exc:
            if not exc.args or not isinstance(exc.args[0], dict) or exc.args[0].get("C") != "28P01":
                raise
        else:
            raise AssertionError("PostgreSQL accepted the previous password")


def status(f, name):
    return json.loads(f.kubectl("get", MR, name, "-o", "json")).get("status", {})


def conditions(s):
    return {c["type"]: c for c in s.get("conditions", [])}


def synced(s):
    values = conditions(s)
    return all(values.get(key, {}).get("status") == "True" for key in ("Ready", "Synced"))


def observe(f, name):
    f.kubectl("create", "-f", "-", data=json.dumps(dict(
        apiVersion="psql.oci.m.upbound.io/v1alpha1", kind="PsqlDbSystem",
        metadata=dict(name=name, annotations={"crossplane.io/external-name": f.db}),
        spec=dict(forProvider=f.spec, managementPolicies=["Observe"],
                  providerConfigRef=dict(name="stage", kind="ProviderConfig")))))
    wait("observation " + name, lambda: synced(status(f, name)))
    s = status(f, name)
    db = s["atProvider"]
    check(db["id"] == f.db and db["adminUsername"] == ADMIN and db["primaryDbInstanceId"],
          "Observed the wrong database or administrator")
    check(not db.get("appliedCredentialRevision") and not s.get("passwordResetAttempt"),
          "Observe recorded a credential update")


def secret(f, name, value):
    f.kubectl("apply", "--server-side", "-f", "-", data=json.dumps(dict(
        apiVersion="v1", kind="Secret", metadata=dict(name=name),
        data={k: base64.b64encode(v.encode()).decode() for k, v in
              {"password": value, "type": "PLAIN_TEXT"}.items()})))


def adopt(f, name, value, username=ADMIN, **drift):
    secret(f, name, value)
    details = dict(passwordSecretRef=dict(name=name, key="password"),
                   passwordTypeSecretRef=dict(name=name, key="type"))
    credentials = [dict(username=username, passwordDetails=[details])]
    spec = dict(managementPolicies=POLICIES, forProvider=dict(credentials=credentials, **drift))
    f.kubectl("patch", MR, name, "--type=merge", "-p", json.dumps(dict(spec=spec)))


def abandon(f, name):
    policy = json.loads(f.kubectl("get", MR, name, "-o", "json"))["spec"]["managementPolicies"]
    check(policy == POLICIES, "Refusing to remove a resource with unexpected permissions")
    f.kubectl("delete", MR, name, "--wait=true", "--timeout=120s")


def failure(f, name, expected):
    def rejected():
        s = status(f, name)
        check(not s.get("atProvider", {}).get("appliedCredentialRevision"), "Unexpected credential update")
        errors = [c.get("message", "").lower() for c in conditions(s).values() if c["status"] == "False"]
        check(not any("panic" in error for error in errors), f"Provider panic during {name}")
        return any(expected.lower() in error for error in errors)

    wait(f"{name} should fail with {expected}", rejected)


def applied(f, name, previous=None):
    def complete():
        s = status(f, name)
        db = s.get("atProvider", {})
        record = json.loads(s.get("passwordResetAttempt") or "{}")
        revision = db.get("appliedCredentialRevision")
        if (synced(s) and db.get("id") == f.db and revision and revision != previous
                and record.get("intent") == revision and record.get("outcome") in ("ACCEPTED", "SUCCEEDED")):
            return record

    return wait("credential update " + name, complete)


def interrupted(f, name, baseline, old, new, checkpoint):
    previous = status(f, name)["atProvider"].get("appliedCredentialRevision")
    trace = f.tmp / "trace"
    trace.unlink(missing_ok=True)
    if previous:
        secret(f, name, new)
    else:
        adopt(f, name, new)
    with controller(f, "crash") as proc:
        check(proc.wait(timeout=180) == 86, "Did not crash at HTTP 202")
    s = status(f, name)
    pending = json.loads(s["passwordResetAttempt"])
    check(s["atProvider"].get("appliedCredentialRevision") == previous and not pending.get("work")
          and not pending.get("outcome") and pending["intent"] != previous, "Receipt saved before crash")
    digest = hashlib.sha256(pending["token"].encode()).hexdigest()
    check(trace.read_text().splitlines() == [digest], "First POST used the wrong retry token")
    operation = "rotation" if previous else "adoption"
    checkpoint(operation + "-crash")
    with controller(f, "replay"):
        receipt = applied(f, name, previous)
        check(receipt["token"] == pending["token"] and receipt["replayed"], "Attempt was replaced")
        check(trace.read_text().splitlines() == [digest, digest], "Expected one replay with the same token")
        verify(f, baseline, new, old)
        checkpoint(operation + "-replay")
        abandon(f, name)
    verify(f, baseline, new)
    print("PASS", name, "crash recovery, same retry token, data and configuration preserved")


def exercise(f, checkpoint=lambda step: None):
    print("Waiting for the database and TLS tunnel")
    f.tunnel()
    f.sql(f.initial, seed=True)
    baseline = settings(f)
    instances = {node["id"] for node in baseline["instances"]}
    check(len(instances) == 2 and baseline["instance-ocpu-count"] == 2
          and baseline["instance-memory-size-in-gbs"] == 32, "Unexpected test database size")
    print("Verified two instances with 2 OCPUs and 32 GB each")
    guard = "cannot adopt credentials while changing"
    for name, expected, changes in [
        ("remove-replica", guard, dict(instanceCount=1)),
        ("reduce-cpu", guard, dict(instanceOcpuCount=1)),
        ("reduce-memory", guard, dict(instanceMemorySizeInGbs=16)),
        ("wrong-user", "credentials.0.username", dict(username="wrongadmin")),
        ("drift", "instances_details",
         dict(instancesDetails=[dict(displayName="replacement")], displayName="unwanted-change")),
    ]:
        print("Testing", name)
        with controller(f):
            observe(f, name)
            if name == "remove-replica":
                primary = status(f, name)["atProvider"]["primaryDbInstanceId"]
                check(primary in instances, "Cannot identify the replica")
                replica, = instances - {primary}
                changes["patchOperations"] = [dict(operation="REMOVE", selection=f"instances[?id == '{replica}']")]
            adopt(f, name, password(), **changes)
            failure(f, name, expected)
            verify(f, baseline, f.initial)
            if expected == guard:
                check(not status(f, name).get("passwordResetAttempt"), "Unexpected reset attempt")
                checkpoint(name)
            abandon(f, name)
            verify(f, baseline, f.initial)
        print("PASS", name, "rejected and abandoned, original login, data and configuration preserved")

    with controller(f, "deny"):
        observe(f, "denied")
        adopt(f, "denied", password())
        failure(f, "denied", "E2E reset denied")
        verify(f, baseline, f.initial)
    corrected = password()
    secret(f, "denied", corrected)
    with controller(f):
        applied(f, "denied")
        verify(f, baseline, corrected, f.initial)
        checkpoint("permission-recovery")
        abandon(f, "denied")
    verify(f, baseline, corrected)
    print("PASS permission restored after Secret change and restart, data and configuration preserved")

    adopted, rotated, recovered = password(), password(), password()
    with controller(f, "invalid"):
        observe(f, "takeover")
        verify(f, baseline, corrected)
        checkpoint("observe")
        adopt(f, "takeover", "short")
        failure(f, "takeover", "InvalidParameter")
        record = json.loads(status(f, "takeover")["passwordResetAttempt"])
        check(record.get("outcome") == "INVALID_PARAMETER", "Missing durable rejection")
        verify(f, baseline, corrected)
    with controller(f, "retry"):
        wait("restarted controller recognized rejection", (f.tmp / "trace.blocked").exists)
        digest = hashlib.sha256(record["token"].encode()).hexdigest()
        check((f.tmp / "trace").read_text().splitlines() == [digest], "Retried an invalid password")
        checkpoint("rejection")
        print("PASS invalid password rejected exactly once across restart")
        secret(f, "takeover", adopted)
        receipt = applied(f, "takeover")
        corrected_digest = hashlib.sha256(receipt["token"].encode()).hexdigest()
        check(corrected_digest != digest and (f.tmp / "trace").read_text().splitlines() == [digest, corrected_digest],
              "Expected one new POST after Secret correction")
        verify(f, baseline, adopted, corrected)
        checkpoint("adopted")
    print("PASS adoption, new login works, old login rejected, data and configuration preserved")
    interrupted(f, "takeover", baseline, adopted, rotated, checkpoint)
    with controller(f):
        observe(f, "interrupted-adoption")
    interrupted(f, "interrupted-adoption", baseline, rotated, recovered, checkpoint)


if __name__ == "__main__":
    with disposable() as fixture:
        build(fixture.tmp)
        fixture.provision()
        exercise(fixture)
