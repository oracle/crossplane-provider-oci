# Copyright (c) 2026 Oracle and/or its affiliates
# Licensed under the Apache License, Version 2.0.
"""Disposable OCI PostgreSQL system, TLS tunnel and isolated Kubernetes cluster."""

import base64
import ipaddress
import json
import os
import secrets
import socket
import ssl
import subprocess
import tempfile
import time
from contextlib import ExitStack, closing, contextmanager
from pathlib import Path

import pg8000.dbapi

ROOT = Path(__file__).resolve().parents[3]
ADMIN = "adopttest"


def run(*args, data=None, timeout=180, env=None):
    return subprocess.run(args, env=env, input=data, text=True, stdout=subprocess.PIPE,
                          check=True, timeout=timeout).stdout.strip()


def wait(label, check, timeout=180, interval=3):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = check()
        if result:
            return result
        time.sleep(interval)
    raise TimeoutError(label)


def password():
    return "Az8!" + secrets.token_hex(13)


def stop(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


class Fixture:
    def __init__(self, tmp, stack):
        self.tmp, self.stack = tmp, stack
        self.name = "psql-e2e-" + secrets.token_hex(6)
        self.region = os.environ["OCI_REGION"]
        self.compartment = os.environ["OCI_COMPARTMENT_ID"]
        self.subnet = os.environ["OCI_SUBNET_ID"]
        self.cidr = str(ipaddress.IPv4Address(os.environ["BASTION_CLIENT_IP"])) + "/32"
        self.initial = password()
        self.spec = dict(compartmentId=self.compartment, displayName=self.name, dbVersion="17",
                         instanceCount=1, instanceOcpuCount=1, instanceMemorySizeInGbs=16,
                         shape="PostgreSQL.VM.Standard.E5.Flex", systemType="OCI_OPTIMIZED_STORAGE",
                         freeformTags={"adoption-test": self.name},
                         storageDetails=[dict(isRegionallyDurable=True, systemType="OCI_OPTIMIZED_STORAGE")],
                         networkDetails=[dict(subnetId=self.subnet, isReaderEndpointEnabled=False)])

    def oci(self, *args):
        raw = run("oci", *args, "--profile", "DEFAULT", "--auth", "security_token",
                  "--region", self.region, "--output", "json", timeout=1100)
        return json.loads(raw)["data"] if raw else None

    def database(self):
        return self.oci("psql", "db-system", "get", "--db-system-id", self.db)

    def delete(self, service, kind, flag, ocid):
        # OCI rejects deletion while the database is still being created.
        if kind == "db-system":
            wait("database can be deleted", lambda: self.database()["lifecycle-state"] != "CREATING", 1200, 20)
        obj = self.oci(service, kind, "get", flag, ocid)
        if kind == "session":
            owned = obj["bastion-id"] == self.bastion and obj["display-name"] == self.name
        else:
            owned = (obj["compartment-id"] == self.compartment and
                     obj["freeform-tags"].get("adoption-test") == self.name)
        if not owned or obj["id"] != ocid:
            raise RuntimeError(f"Refusing to delete unverified {kind}")
        self.oci(service, kind, "delete", flag, ocid, "--force",
                 "--wait-for-state", "SUCCEEDED", "--max-wait-seconds", "960")
        print("Deleted", kind)

    def provision(self):
        print("Creating disposable resources", self.name)
        payload = dict(self.spec, credentials=dict(username=ADMIN, passwordDetails=dict(
            passwordType="PLAIN_TEXT", password=self.initial)))
        for key in ("storageDetails", "networkDetails"):
            payload[key] = payload[key][0]
        path = self.tmp / "create.json"
        path.write_text(json.dumps(payload))
        self.db = self.oci("psql", "db-system", "create", "--from-json", path.as_uri())["id"]
        self.stack.callback(self.delete, "psql", "db-system", "--db-system-id", self.db)
        path.unlink()
        self.bastion = self.oci("bastion", "bastion", "create", "--bastion-type", "STANDARD",
                                "--compartment-id", self.compartment, "--target-subnet-id", self.subnet,
                                "--name", self.name, "--client-cidr-list", json.dumps([self.cidr]),
                                "--freeform-tags", json.dumps(self.spec["freeformTags"]))["id"]
        self.stack.callback(self.delete, "bastion", "bastion", "--bastion-id", self.bastion)

    def kubectl(self, *args, data=None):
        return run("kubectl", "--kubeconfig", self.tmp / "kubeconfig", "--context",
                   "kind-" + self.name, "-n", "default", *args, data=data)

    def cluster(self):
        flags = ("--name", self.name, "--kubeconfig", self.tmp / "kubeconfig")
        self.stack.callback(run, "kind", "delete", "cluster", *flags)
        run("kind", "create", "cluster", *flags, "--image",
            os.getenv("KIND_IMAGE", "kindest/node:v1.36.1"), timeout=420)
        crds = ROOT / "package/crds"
        files = [p for pattern in ("oci.*yaml", "psql.*yaml") for p in crds.glob(pattern)]
        self.kubectl("apply", "--server-side", *(arg for p in files for arg in ("-f", p)))
        self.kubectl("wait", "--for=condition=Established", "crd", "--all", "--timeout=90s")
        auth = dict(auth="SecurityToken", config_file_profile="DEFAULT", region=self.region)
        self.kubectl("create", "-f", "-", data=json.dumps(dict(
            apiVersion="v1", kind="Secret", metadata=dict(name="oci-session"),
            stringData=dict(credentials=json.dumps(auth)))))
        self.kubectl("create", "-f", "-", data=json.dumps(dict(
            apiVersion="oci.m.upbound.io/v1beta1", kind="ProviderConfig", metadata=dict(name="stage"),
            spec=dict(credentials=dict(source="Secret", secretRef=dict(
                name="oci-session", namespace="default", key="credentials"))))))

    def tunnel(self):
        wait("database ACTIVE", lambda: self.database()["lifecycle-state"] == "ACTIVE", 1200, 20)
        details = self.oci("psql", "connection-details", "get", "--db-system-id", self.db)
        endpoint = details["primary-db-endpoint"]
        self.host = endpoint["fqdn"]
        ip = ipaddress.IPv4Address(endpoint["ip-address"])
        if not ip.is_private or not self.host:
            raise RuntimeError("Expected a private PostgreSQL primary")
        cert = details["ca-certificate"].strip()
        if not cert.startswith("-----BEGIN"):
            cert = base64.b64decode(cert).decode()
        self.tls = ssl.create_default_context(cadata=cert)
        key = self.tmp / "key"
        run("ssh-keygen", "-q", "-t", "rsa", "-b", "3072", "-N", "", "-f", key)
        session = self.oci("bastion", "session", "create-port-forwarding", "--bastion-id", self.bastion,
                           "--display-name", self.name, "--ssh-public-key-file", str(key) + ".pub",
                           "--target-private-ip", str(ip), "--target-port", "5432", "--session-ttl", "1800")["id"]
        self.stack.callback(self.delete, "bastion", "session", "--session-id", session)
        wait("Bastion session ACTIVE", lambda: self.oci("bastion", "session", "get",
             "--session-id", session)["lifecycle-state"] == "ACTIVE")
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            self.address = probe.getsockname()

        def connect():
            ssh = subprocess.Popen([
                "ssh", "-F", "/dev/null", "-NT", "-oBatchMode=yes", "-oIdentitiesOnly=yes",
                "-oConnectTimeout=10", "-oExitOnForwardFailure=yes", "-oStrictHostKeyChecking=accept-new",
                f"-oUserKnownHostsFile={self.tmp}/hosts", "-i", key, "-L",
                f"127.0.0.1:{self.address[1]}:{ip}:5432", f"{session}@host.bastion.{self.region}.oci.oraclecloud.com"])
            self.stack.callback(stop, ssh)
            for _ in range(15):
                if ssh.poll() is not None:
                    return False
                try:
                    with socket.create_connection(self.address, timeout=1):
                        return True
                except OSError:
                    time.sleep(1)
            stop(ssh)
            return False

        wait("SSH tunnel", connect, 90, 5)

    def sql(self, value, seed=False):
        with closing(socket.create_connection(self.address, timeout=10)) as sock:
            with pg8000.dbapi.connect(user=ADMIN, database="postgres", password=value, sock=sock,
                                      host=self.host, ssl_context=self.tls, timeout=10) as conn:
                with closing(conn.cursor()) as cursor:
                    if seed:
                        cursor.execute("CREATE TABLE adoption_probe (marker text PRIMARY KEY)")
                        cursor.execute("INSERT INTO adoption_probe VALUES (%s)", (self.name,))
                        conn.commit()
                    cursor.execute("SELECT marker, current_user, pg_is_in_recovery() FROM adoption_probe")
                    if [tuple(row) for row in cursor.fetchall()] != [(self.name, ADMIN, False)]:
                        raise RuntimeError("Unexpected data or primary identity")


@contextmanager
def disposable():
    if os.environ.get("RUN_PSQL_E2E") != "1":
        raise SystemExit("Set RUN_PSQL_E2E=1 to create billable OCI resources")
    os.umask(0o077)
    root = Path(os.environ.get("PSQL_TEST_TMP", ROOT / "tmp"))
    root.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=root.resolve(), prefix="psql-") as folder, ExitStack() as stack:
        tmp = Path(folder)
        (tmp / "CHAT_OWNER").write_text(os.getenv("CHAT_OWNER", "psql adoption E2E") + "\n")
        os.environ["TMPDIR"] = folder
        fixture = Fixture(tmp, stack)
        fixture.cluster()
        yield fixture
