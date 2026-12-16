# PostgreSQL adoption E2E test

This opt-in test creates a **billable** PostgreSQL 17 database, a temporary OCI Bastion and port forwarding session, and a local Kind cluster. It never accepts an existing database ID. It uses the namespaced provider with `Observe` followed by `Observe` and `Update`. The test deletes the database through the OCI CLI after verifying that removing the Kubernetes resource preserved it.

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

- Try the wrong administrator, a simulated reset denial, and a replacement-required instance change combined with a display name change. After each failure, remove the managed resource and verify that the original database, password, settings and data survived.
- Submit an invalid password. Verify that a restarted controller processes the rejection without sending another reset. Correct the Secret and check that exactly one new request succeeds.
- After adoption, stop the controller, change the Secret and restart. Interrupt the reset immediately after HTTP 202. Repeat the interruption during a fresh adoption.
- Verify that the pending attempt survives, the replay sends the same retry token, and the new login works. Token reuse cannot prove how many times OCI executed a reset internally.

A Go build overlay injects the HTTP 403 denial, records token digests, marks when a restart encounters the stored rejection and exits at the crash point. The normal provider binary handles the other scenarios. There are no test hooks in the shipped provider.

The test prints a unique resource name at startup. Cleanup runs on normal exit, test failure and Ctrl-C. If the process is killed or the OCI session expires, check for the printed name in Kind and OCI. Verify the `adoption-test` tag before removing leftover resources. Delete the port forwarding session before deleting the Bastion.
