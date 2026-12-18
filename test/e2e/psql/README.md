# PostgreSQL adoption E2E test

This opt-in test creates a **billable** PostgreSQL 17 database with a primary and one replica (2 OCPUs and 32 GB of memory per instance), a temporary OCI Bastion and port forwarding session, and a local Kind cluster. It never accepts an existing database ID. It uses the namespaced provider with `Observe` followed by `Observe` and `Update`. The test deletes the database through the OCI CLI after verifying that removing the Kubernetes resource preserved it.

Use a dedicated test compartment in a commercial OCI region with PostgreSQL E5 Flex capacity. Supply a private subnet that permits the Bastion to reach PostgreSQL on TCP 5432. Allow SSH to the regional Bastion endpoint from your workstation. The test permits a single public IPv4 address for SSH.

Install Go as specified in the repository, Docker, Kind, kubectl, OpenSSH, Python 3.10 or later, and the OCI CLI. Authenticate the `DEFAULT` security token profile with enough time for provisioning, testing, and cleanup. The account needs permission to manage the test database, Bastion and session and to use the subnet. No shared IAM policy changes are required.

From the repository root, in a Python virtual environment, run the following commands with your own values.

```bash
python3 -m pip install pg8000==1.31.8
export OCI_REGION=us-ashburn-1
export OCI_COMPARTMENT_ID='<test compartment OCID>'
export OCI_SUBNET_ID='<test subnet OCID>'
export BASTION_CLIENT_IP='<public IPv4 address used for outbound SSH>'
oci session validate --profile DEFAULT --auth security_token --region "$OCI_REGION"
RUN_PSQL_E2E=1 python3 -Bu test/e2e/psql/adoption.py
```

Set `KIND_IMAGE` to use an internal mirror of the Kind node image. Set `PSQL_TEST_TMP` to select a private temporary directory under the workspace. The default parent is `tmp` at the repository root.

The test seeds a table and compares the database OCID, primary login, sentinel row and OCI database settings before and after adoption. It ignores the service update timestamp. It checks that the previous password fails with SQLSTATE `28P01`.

- Combine credential adoption with replica removal, an OCPU reduction and a memory reduction in three separate attempts. Verify that the provider rejects each attempt before recording a reset and that the original password, data and database configuration still match.
- Try the wrong administrator and a replacement-required instance change combined with a display name change. After each failure, remove the managed resource and verify that the original database, password, settings and data survived.
- Simulate HTTP 403 on the first reset and verify that the original password still works. Change the Secret, restart with permission to reset, and verify that the new password works on the same database.
- Submit an invalid password. Verify that a restarted controller processes the rejection without sending another reset. Correct the Secret and check that exactly one new request succeeds.
- After adoption, stop the controller, change the Secret and restart. Interrupt the reset immediately after HTTP 202. Repeat the interruption during a fresh adoption.
- Verify that the pending attempt survives, the replay sends the same retry token, and the new login works. Token reuse cannot prove how many times OCI executed a reset internally.

A Go build overlay injects the HTTP 403 denial, records token digests, marks when a restart encounters the stored rejection and exits at the crash point. The normal provider binary handles the other scenarios. There are no test hooks in the shipped provider.

The test prints a unique resource name at startup. Cleanup runs on normal exit, test failure and Ctrl-C. If the process is killed or the OCI session expires, check for the printed name in Kind and OCI. Verify the `adoption-test` tag before removing leftover resources. Delete the port forwarding session before deleting the Bastion.

## Run with Argo Workflows on Rancher Desktop

Use the prerequisites and environment variables above. Enable the Docker engine in Rancher Desktop and install the Argo CLI. Run this command from the repository root in place of the standalone command. Each run creates a new billable database.

```bash
DOCKER_CONTEXT=rancher-desktop RUN_PSQL_E2E=1 python3 -Bu test/e2e/psql/argo_e2e.py
```

The runner creates an isolated Kind cluster on the Rancher Desktop engine, installs Argo Workflows v3.7.6 and submits [the adoption workflow](../../../argo/workflows/psql-adoption.yaml). The runner uses a private kubeconfig and strips inherited `ARGO_*` settings from Argo CLI calls. It leaves the current Kubernetes context alone. Run the Python entry point so that the workflow can coordinate with the local provider and TLS client.

Argo checks the database ID and management policies at eleven points. The checks cover all three rejected scaling attempts, permission recovery, observation, rejection after restart, corrected credentials, and the pending and recovered status for both crashes. The workflow service account can read PostgreSQL resources and report task results. It cannot read Secrets or modify the database. The host stops the provider after HTTP 202 and waits for Argo to check the pending attempt before it starts the replacement process. The final step waits for the host to verify that the database and data survived removal of the managed resource.

The runner prints the Argo result before it deletes the cluster. Save stdout and stderr to retain the results. A successful run requires both a successful workflow and a zero exit code from the runner, including cleanup.

If the cluster cannot pull images, set `ARGO_INSTALL` to a local copy of the Argo v3.7.6 install manifest and `ARGO_IMAGES` to a Docker image archive for the node architecture. Include `quay.io/argoproj/workflow-controller:v3.7.6`, `quay.io/argoproj/argoexec:v3.7.6`, `quay.io/argoproj/argocli:v3.7.6` and `alpine/k8s:1.31.13`.
