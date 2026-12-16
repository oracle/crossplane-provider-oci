# Quick Start

This guide walks through the process to install the OCI official provider-family.

To use OCI official provider-family, make sure you have installed Crossplane into your Kubernetes cluster. Follow installation of the `Provider`, applying a `ProviderConfig`, and creating the managed resource in OCI via Kubernetes.

## Install the official OCI provider-family
Install the official provider-family into the Kubernetes cluster with a Kubernetes configuration file. For instance, let's install the `provider-oci-objectstorage`

The first provider installed of a family also installs an extra provider-family Provider. The provider-family provider manages the `ProviderConfig` for all other providers in the same family.

> [!NOTE]
> Always install the family provider first to ensure anticipated/right version of image is pulled. Installing sub-provider first creates a missing dependency issue, which the crossplane package-manager always resolves by pulling latest family provider image. It might lead to unexpected behavior. 
 
> [!IMPORTANT]
> Adhere to the following naming format for family provider as: `(organization)-(provider-name)`, eg: oracle-provider-family-oci. 
> When pulling the image from a registry, crossplane refers to the name as `registry.io/organization/provider-name:tags`, eg: ghcr.io/oracle/provider-family-oci:v1.1.0.
> Crossplane behavior and corresponding steps to resolve conflict detailed in section: [Owner references conflict](#owner-references-conflict)

```bash
cat <<EOF | kubectl apply -f -
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: oracle-provider-family-oci
spec:
  package: ghcr.io/oracle/provider-family-oci:v1.1.0
---
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: provider-oci-objectstorage
spec:
  package: ghcr.io/oracle/provider-oci-objectstorage:v1.1.0
EOF
```

Apply this configuration with `kubectl apply -f`.

After installing the provider, verify the install with `kubectl get providers`.

```bash
kubectl get providers
```         
```        
# Sample output
NAME                                INSTALLED   HEALTHY   PACKAGE                                                          AGE
oracle-provider-oci-family          True        True      ghcr.io/oracle/provider-family-oci:v1.1.0          3m3s
provider-oci-objectstorage          True        True      ghcr.io/oracle/provider-oci-objectstorage:v1.1.0   3m2s
```

It may take up to 5 minutes to report `HEALTHY`.

### Optional: Pulling images from private registry
If you are required to pull images from private registries instead of `ghcr.io`. Mirror the images into, for example `registry1.io`, then utilize the following `ImageConfig` sample to rewrite image paths and configure a pull secret. 

[The official crossplane documents](https://docs.crossplane.io/latest/packages/image-configs/#rewriting-image-paths) covers the rewrite image paths in more details.
```
---
apiVersion: pkg.crossplane.io/v1beta1
kind: ImageConfig
metadata:
  name: private-registry-rewrite
spec:
  matchImages:
    - prefix: ghcr.io
  rewriteImage:
    prefix: registry1.io

# Configure pull secrets for registry1.io
---
apiVersion: pkg.crossplane.io/v1beta1
kind: ImageConfig
metadata:
  name: private-registry-auth
spec:
  matchImages:
    - type: Prefix
      prefix: registry1.io
  registry:
    authentication:
      pullSecretRef:
        name: private-registry-credentials
```

## Configure family provider for OCI

The official provider-family requires credentials to create and manage OCI resources. Choose one of the following authentication methods:

### API Key Authentication

This is the traditional method using OCI API keys.

1. Create a secret by using the following command.
   ```bash
   kubectl create secret generic oci-creds \
   --namespace=crossplane-system \
   --from-literal=credentials='{
   "tenancy_ocid": "REPLACE_WITH_YOUR_TENANCY_OCID",
   "user_ocid": "REPLACE_WITH_YOUR_USER_OCID",
   "private_key": "-----BEGIN RSA PRIVATE KEY-----\nMIIE...REPLACE_WITH_YOUR_KEY_CONTENT...AB\n-----END RSA PRIVATE KEY-----\n",
   "fingerprint": "REPLACE_WITH_YOUR_FINGERPRINT",
   "region": "REPLACE_WITH_YOUR_REGION",
   "auth": "ApiKey"
   }'
   ```
   `private_key` must be the full PEM private key with newline characters escaped as `\n` and a trailing newline at the end.
   If your key content includes additional lines (for example, `OCI_API_KEY`), keep them inside the same quoted `private_key` value and escape each newline as `\n`.
   **Note:** Refer to `examples/providerconfig/secret.yaml.tmpl` for all available options. Additional reference [SDKConfig](https://docs.oracle.com/en-us/iaas/Content/API/Concepts/sdkconfig.htm).

### Instance Principal Authentication

This method uses OCI Instance Principal for authentication when running on OCI compute instances.

1. Create a secret by using the following command.
   ```bash
   kubectl create secret generic oci-creds \
   --namespace=crossplane-system \
   --from-literal=credentials='{
   "tenancy_ocid": "REPLACE_WITH_YOUR_TENANCY_OCID",
   "auth": "InstancePrincipal",
   "region": "REPLACE_WITH_YOUR_REGION"
   }'
   ```

### Workload Identity Authentication

This method uses OCI Workload Identity for authentication in OKE environments.

1. Create a service account for the provider.
   ```bash
   cat <<EOF | kubectl apply -f -
   apiVersion: v1
   kind: ServiceAccount
   metadata:
     name: crossplane-provider-oci
     namespace: crossplane-system
   EOF
   ```

2. Create the necessary IAM policies in OCI.

   Create policies that allow the workload identity to access OCI resources. Example policy statement (replace placeholders with your values):

   ```
   Allow any-user to <verb> <resource> in <location> where all {
   request.principal.type = 'workload',
   request.principal.namespace = '<namespace-name>',
   request.principal.service_account = '<service-account-name>',
   request.principal.cluster_id = '<cluster-ocid>'}
   ```

3. Configure provider runtime and credentials for Workload Identity.

   ```bash
   cat <<EOF | kubectl apply -f -
   ---
   apiVersion: pkg.crossplane.io/v1beta1
   kind: DeploymentRuntimeConfig
   metadata:
     name: oci-environment-config
   spec:
     deploymentTemplate:
       spec:
         selector: {}
         template:
           spec:
             containers:
               - name: package-runtime
                 env:
                   - name: OCI_RESOURCE_PRINCIPAL_VERSION # Set the required environment variables for Workload Identity
                     value: "2.2"
                   - name: OCI_RESOURCE_PRINCIPAL_REGION
                     value: REPLACE_WITH_YOUR_REGION
                   - name: OCI_RESOURCE_PRINCIPAL_WORKLOAD_IDENTITY
                     value: "1"
   ---
   apiVersion: pkg.crossplane.io/v1
   kind: Provider
   metadata:
     name: oracle-provider-family-oci
   spec:
     package: ghcr.io/oracle/provider-family-oci:v1.1.0
     runtimeConfigRef:
       name: oci-environment-config
   ---
   apiVersion: pkg.crossplane.io/v1
   kind: Provider
   metadata:
     name: provider-oci-objectstorage
   spec:
     package: ghcr.io/oracle/provider-oci-objectstorage:v1.1.0
     runtimeConfigRef:
       name: oci-environment-config
   ---
   apiVersion: v1
   kind: Secret
   metadata:
     name: oci-creds
     namespace: crossplane-system
   type: Opaque
   stringData:
     credentials: |
       {
         "auth": "OKEWorkloadIdentity",
         "region": "REPLACE_WITH_YOUR_REGION"
       }
   EOF
   ```

For separate tenant ServiceAccount identities on a shared OKE provider runtime,
see [Namespaced ServiceAccount authentication](namespaced-serviceaccount-auth.md).
This uses a namespace-local TokenRequest instead of the provider pod's mounted
token and requires matching controller/CRD support and explicit RBAC grants.

### Workload Identity Federation Authentication for Non-OKE

This method uses a projected Kubernetes service account token for provider authentication in non-OKE Kubernetes clusters, including self-managed clusters.

Before creating the credentials secret, configure an OCI Identity Propagation Trust for the Kubernetes token issuer and IAM policies for the federated workload. For the full setup flow, including how to collect the Kubernetes token issuer, subject, and JWKS public key, see [Non-OKE Kubernetes Workload Identity Authentication](non-oke-workload-identity-auth.md).

1. Create a service account for the provider.
   ```bash
   cat <<EOF | kubectl apply -f -
   apiVersion: v1
   kind: ServiceAccount
   metadata:
     name: crossplane-oci-provider-wif
     namespace: crossplane-system
   EOF
   ```

2. Configure a runtime token mount for the provider.

   The token path must match the `workload_identity_token_path` value in the credentials secret. This example uses `/var/run/secrets/tokens/oci`.

   ```bash
   cat <<EOF | kubectl apply -f -
   apiVersion: pkg.crossplane.io/v1beta1
   kind: DeploymentRuntimeConfig
   metadata:
     name: oci-wif-runtime
   spec:
     deploymentTemplate:
       spec:
         selector: {}
         template:
           spec:
             serviceAccountName: crossplane-oci-provider-wif
             containers:
               - name: package-runtime
                 volumeMounts:
                   - name: oci-wif-token
                     mountPath: /var/run/secrets/tokens
                     readOnly: true
             volumes:
               - name: oci-wif-token
                 projected:
                   sources:
                     - serviceAccountToken:
                         path: oci
                         expirationSeconds: 3600
                         audience: https://kubernetes.default.svc.cluster.local
   ---
   apiVersion: pkg.crossplane.io/v1
   kind: Provider
   metadata:
     name: oracle-provider-family-oci
   spec:
     package: ghcr.io/oracle/provider-family-oci:v1.1.0
     runtimeConfigRef:
       name: oci-wif-runtime
   ---
   apiVersion: pkg.crossplane.io/v1
   kind: Provider
   metadata:
     name: provider-oci-objectstorage
   spec:
     package: ghcr.io/oracle/provider-oci-objectstorage:v1.1.0
     runtimeConfigRef:
       name: oci-wif-runtime
   EOF
   ```

3. Create the credentials secret for Workload Identity Federation.

   ```bash
   kubectl create secret generic oci-creds \
   --namespace=crossplane-system \
   --from-literal=credentials='{
   "auth": "WorkloadIdentityFederation",
   "region": "REPLACE_WITH_YOUR_REGION",
   "workload_identity_token_path": "/var/run/secrets/tokens/oci",
   "token_exchange_domain_url": "https://REPLACE_WITH_IDENTITY_DOMAIN_URL",
   "token_exchange_auth": "OAuthClientCredentials",
   "token_exchange_client_id": "REPLACE_WITH_OAUTH_CLIENT_ID",
   "token_exchange_client_secret": "REPLACE_WITH_OAUTH_CLIENT_SECRET",
   "token_exchange_requested_token_type": "urn:oci:token-type:oci-rpst",
   "token_exchange_subject_token_type": "jwt",
   "token_exchange_resource_type": "k8sworkload",
   "token_exchange_rpst_exp": "3600"
   }'
   ```

After choosing one authentication method above, create the ProviderConfig objects that match your workloads:

- **Legacy resources (`*.oci.upbound.io`)** continue to use a cluster-scoped `ProviderConfig.oci.upbound.io`.
- **Modern namespaced resources (`*.oci.m.upbound.io`)** default to a cluster-scoped `ClusterProviderConfig.oci.m.upbound.io`.
- **Optional isolation:** create additional namespaced `ProviderConfig.oci.m.upbound.io` objects (one per namespace) when teams need their own credentials stored with namespace-local secrets.

Register the cluster-wide configs:
```bash
cat <<EOF | kubectl apply -f -
apiVersion: oci.m.upbound.io/v1beta1
kind: ClusterProviderConfig
metadata:
  name: default
spec:
  credentials:
    source: Secret
    secretRef:
      name: oci-creds
      namespace: crossplane-system
      key: credentials
---
apiVersion: oci.upbound.io/v1beta1
kind: ProviderConfig
metadata:
  name: default
spec:
  credentials:
    source: Secret
    secretRef:
      name: oci-creds
      namespace: crossplane-system
      key: credentials
EOF
```

To isolate a namespace, create a namespaced ProviderConfig that references a secret in that namespace (repeat per namespace as needed):
```bash
cat <<EOF | kubectl apply -f -
apiVersion: oci.m.upbound.io/v1beta1
kind: ProviderConfig
metadata:
  name: default
  namespace: <target-namespace>
spec:
  credentials:
    source: Secret
    secretRef:
      name: oci-creds
      namespace: <target-namespace>
      key: credentials
EOF
```

> [!NOTE]
> If the provider configuration is incorrect (for example, wrong credentials or authentication settings), managed resources can report `READY=False` and `SYNCED=False` until the configuration is fixed.
>
> `ClusterProviderConfig.oci.m.upbound.io` is the modern default for namespaced managed resources (`*.oci.m.upbound.io`). Use namespaced `ProviderConfig.oci.m.upbound.io` objects when you need per-namespace credential isolation.
> Legacy cluster-scoped managed resources (`*.oci.upbound.io`) continue to use `ProviderConfig.oci.upbound.io`.


## Create a managed resource

Create a managed resource to verify the provider-oci-objectstorage is functioning.

Use this command to instruct Crossplane to create the bucket in the OCI tenancy.

```bash
# Edit examples/cluster/objectstorage/v1alpha1/bucket.yaml with your compartment and storage name space as documented.
# Apply the example that creates an Object Storage bucket

# Legacy cluster-scoped example (uses ProviderConfig.oci.upbound.io)
kubectl apply -f examples/cluster/objectstorage/v1alpha1/bucket.yaml
```

For namespaced managed resources (`apiVersion: *.oci.m.upbound.io/*`), the default `ClusterProviderConfig` is used when `providerConfigRef` is omitted. To target a namespace-specific ProviderConfig, set:
```yaml
metadata:
  namespace: <target-namespace>
spec:
  providerConfigRef:
    kind: ProviderConfig
    name: default
```

Apply the namespaced example to create a bucket scoped to `<target-namespace>` (e.g: namespace1):
```bash
# Modern namespaced example (uses namespaced ProviderConfig when specified)
kubectl apply -f examples/namespaced/objectstorage/v1alpha1/bucket.yaml
```

For local namespaced secret references inside namespaced resources, do not set `namespace` in the local ref fields.

Verify the status of the resource by running this command (example output is shown).
```bash
kubectl get managed --all-namespaces
kubectl get bucket.objectstorage.oci.upbound.io
kubectl get bucket.objectstorage.oci.m.upbound.io -A
```
```
# Sample output
NAMESPACE             NAME                                            READY   SYNCED   EXTERNAL-NAME                   AGE
                      bucket.objectstorage.oci.upbound.io/bucket1     True    True     n/idimd1fghobk/b/bucket1        10m
namespace1            bucket.objectstorage.oci.m.upbound.io/bucket1   True    True     n/idimd1fghobk/b/bucket1        10m

```
Upbound created the bucket when the values `READY` and `SYNCED` are True. This may take up to 5 minutes.

If the `READY` or `SYNCED` are blank or False use kubectl describe to understand why.

Here is an example of a failure because the `spec.providerConfigRef.name` value in the `Bucket` doesn't match the `ProviderConfig` `metadata.name`.

```bash
kubectl describe bucket.objectstorage.oci.upbound.io bucket1
```
```
# Sample output
Name:         bucket1
Namespace:    
Labels:       provider=oci
Annotations:  <none>
API Version:  objectstorage.oci.upbound.io/v1alpha1
Kind:         Bucket
# Output truncated
Spec:
  Deletion Policy:  Delete
  For Provider:
    Compartment Id:  ocid1.compartment.oc1..xxx
    Name:            bucket1
    Namespace:       id8pypxcqtqs
  Management Policies:
    *
  Provider Config Ref:
    Name:  default
Status:
  At Provider:
  Conditions:
    Last Transition Time:  2025-09-05T20:07:20Z
    Message:               connect failed: cannot get terraform setup: cannot get referenced ProviderConfig: ProviderConfig.oci.upbound.io "default" not found
    Observed Generation:   1
    Reason:                ReconcileError
    Status:                False
    Type:                  Synced
Events:
  Type     Reason                   Age               From                                                        Message
  ----     ------                   ----              ----                                                        -------
  Warning  CannotConnectToProvider  3s (x4 over 10s)  managed/objectstorage.oci.upbound.io/v1alpha1, kind=bucket  cannot get terraform setup: cannot get referenced ProviderConfig: ProviderConfig.oci.upbound.io "default" not found
```

The output indicates the `Bucket` is using a `ProviderConfig` named `default`. The applied `ProviderConfig` is `oci-provider`.

```bash
kubectl get clusterproviderconfigs.oci.m.upbound.io
kubectl get providerconfigs.oci.upbound.io
```

## Observing a managed resource

### Management policies

Crossplane v2 adds `spec.managementPolicies` to every managed resource so you can explicitly scope the actions a controller executes against the target cloud API. The default policy (`"*"` or omitting the field) permits Crossplane to create, observe, update, late-initialize, and delete the external resource. Supplying a narrowed list constrains those operations accordingly:

| `managementPolicies` | Effect | Typical use |
| --- | --- | --- |
| `["*"]` (default) | Full lifecycle: create, observe, update, late-initialize, delete | Standard Crossplane-managed resources |
| `["Observe"]` | Observe-only; Crossplane reads state but never mutates or deletes the cloud resource | Importing pre-existing buckets, VCNs, policies, etc., without risking drift correction |
| `["Observe", "Update"]` | Reconcile changes to an existing resource without permission to create or delete it | Adopt an existing PostgreSQL database |

> [!IMPORTANT]
> `managementPolicies` always overrides `deletionPolicy`. If `Delete` is absent, the external resource is orphaned even when `deletionPolicy: Delete` is set. Conversely, including `Delete` forces cleanup even when `deletionPolicy: Orphan` is specified.

ChildTenancy is a retention-only exception in both scopes. It defaults to
`[Observe, Create]` and rejects `*` and `Delete`. The legacy
`deletionPolicy` accepts only `Orphan`, so deleting the managed resource
retains the OCI child tenancy.


Pair observe-only policies with the `metadata.annotations["crossplane.io/external-name"]` selector (and any compartment / region fields) so the controller can resolve the existing OCI object.

### Example: Observe-only import of an existing KMS Vault

```yaml
cat <<EOF | kubectl apply -f -
apiVersion: kms.oci.m.upbound.io/v1alpha1
kind: Vault
metadata:
  name: vault1
  namespace: <TARGET_NAMESPACE>
  annotations:
    crossplane.io/external-name: <EXTERNAL_RESOURCE_OCID>
spec:
  managementPolicies:
    - Observe
  forProvider:
    compartmentId: <COMPARTMENT_OCID>
    displayName: vault1
  providerConfigRef:
    kind: ProviderConfig
    name: default
EOF
```

Apply the manifest and confirm Crossplane observes the existing vault in KMS without changing it:

```bash
kubectl get vault.kms.oci.m.upbound.io vault1 -A
```

This pattern delivers Kubernetes-level visibility into OCI resources provisioned outside Crossplane while preventing accidental mutation or deletion.

## Adopt PostgreSQL administrator credentials

Adopting credentials **resets the administrator password**. OCI cannot return the current password for comparison. Coordinate the change with applications that use this account and keep an independent way to recover administrator access.

1. Set `crossplane.io/external-name` to the existing database OCID. Start with `spec.managementPolicies: ["Observe"]` and omit credentials. Verify the OCID, primary instance, and `status.atProvider.adminUsername`.
2. Compare the entire manifest with the live database. Match the database version, display name, shape, storage, network, instance count, OCPUs and memory. Omit replica patch operations. If the provider detects another configuration change during credential adoption, it rejects the update before sending a reset or changing the database. Correct the manifest to match OCI before retrying.
3. Set `spec.forProvider.credentials` to the observed administrator username and the password Secret references. Enable only observation and updates in the same change.

   ```yaml
   spec:
     managementPolicies: ["Observe", "Update"]
   ```

4. Verify that the database OCID and configuration stayed the same, check `Ready` and `Synced`, and test a new TLS connection to the primary. Confirm that applications can reconnect and read their data.

To manage a different database, create a separate resource with `Observe`. The provider rejects a change to the external name while credentials are configured and status identifies another database.

The provider also rejects infrastructure changes combined with later password rotations. Complete the password change and verify the new login before changing infrastructure. With `Update` enabled, a separate infrastructure change can still resize the database.

Keep `Create` and `Delete` disabled during adoption. With `["Observe", "Update"]`, removing the managed resource leaves the database in OCI. With `["*"]`, deleting the resource or pruning it through GitOps can delete the database.

If adoption fails, pause reconciliation and check the actual login and database settings before retrying. A failed update can leave a changed password. Pausing does not cancel a request already sent to OCI. To abandon adoption, set the policy back to `["Observe"]` while paused. Verify that the live policy matches, remove the pause, then remove the managed resource. If you use GitOps, apply these changes in order. Removing the resource does not roll back changes already applied.

If OCI denies the first reset request with HTTP 403, restore permission to reset the administrator password. The provider retries with the current Secret. If OCI denies a replay after an uncertain outcome, keep the Secret revision unchanged and restore permission so the provider can retry with the original token. If the Secret already changed, verify the previous outcome before clearing the pending attempt as described below.

If OCI rejects a new reset with HTTP 400 and `InvalidParameter`, the provider records `INVALID_PARAMETER` in `status.passwordResetAttempt`. It stops sending that revision, including after a restart. Correct the Secret or Vault reference to resume. If OCI rejects a replay after an uncertain outcome, verify the earlier reset before clearing the attempt.

OCI can accept a reset without returning a work request ID. In that case the provider records `ACCEPTED` in `status.passwordResetAttempt` and checks that the same database is `ACTIVE` before continuing. If OCI returns a work request ID, the provider waits for that request to succeed. The provider cannot read the password from OCI. To verify the new password, connect to PostgreSQL over TLS.

The provider tracks plaintext credentials by Kubernetes Secret revision. An update to the Secret's metadata or another key can trigger a reset. The first reconciliation after an upgrade can also trigger a reset if the database has managed plaintext credentials and no recorded revision.

See the [PostgreSQL adoption E2E test](../test/e2e/psql/README.md) to exercise this workflow on a disposable database.

## Upgrade a provider that manages PostgreSQL password rotation

Use a rollout with one controller version at a time for `PsqlDbSystem` resources. A running older binary can send an OCI password reset or overwrite a newer status record. Leader election does not coordinate the PostgreSQL and monolith providers with each other.

1. Suspend changes to PostgreSQL credential Secrets and Vault references. Add `crossplane.io/paused: "true"` to the affected managed resources. If GitOps manages them, set the pause in GitOps.
2. Stop the older PostgreSQL and monolith controllers that can reconcile those resources. Wait for their pods to terminate. The paused condition does not cancel an update that already started.
3. Check any outstanding password reset work requests in OCI. If OCI supplied no work request ID, verify the password with a TLS connection to the primary. Keep the resources paused until you know the outcome of any reset whose status record is missing.
4. Install the updated `psqldbsystems.psql.oci.upbound.io` and `psqldbsystems.psql.oci.m.upbound.io` CRDs before resuming. If an older CRD drops the status field, the new controller stops before sending a reset.
5. Start the new controllers and remove the pause after verification. Before a rollback, pause and drain again and resolve any outstanding reset. Keep the updated CRDs until that recovery is complete.

When the `PasswordResetRecorded` condition is true and `status.passwordResetAttempt` is missing, the new controller pauses credential reconciliation. Verify the previous reset in OCI before clearing the condition and attempt through the status subresource. Clearing them allows a new reset.

## Delete the managed resource

Remove the managed resources by using the matching manifest(s). Verify removal of the buckets afterwards.

```bash
# Legacy cluster-scoped bucket
kubectl delete -f examples/cluster/objectstorage/v1alpha1/bucket.yaml

# Namespaced bucket (repeat per namespace if you created multiple)
kubectl delete -f examples/namespaced/objectstorage/v1alpha1/bucket.yaml
```
```
# Sample output
bucket.objectstorage.oci.upbound.io "bucket1" deleted
bucket.objectstorage.oci.m.upbound.io "bucket1" deleted
```

```bash
kubectl get bucket.objectstorage.oci.upbound.io
kubectl get bucket.objectstorage.oci.m.upbound.io -A
```
```
# Sample output
No resources found
```
> [!Warning]
> Never delete providers before deleting managed resources to avoid dangling resource.

## Delete the providers

Remove the installed providers by
```bash
kubectl delete providers/provider-oci-objectstorage

kubectl delete providerconfig/default

kubectl delete providers/oracle-provider-oci-family
```

> [!NOTE]
> The package manager requires that the `oracle-provider-oci-family` image be pulled from the same registry if any sub-provider is installed through pull. Ensure consistency in the image source to avoid conflicts.

> [!Warning]
> Never delete a family provider before deleting its sub-providers. Deleting a family provider while sub-providers are still installed can lead to unexpected behavior and potential errors.

## Owner references conflict
Crossplane’s package manager establishes an ownership chain between a family Provider (parent) and each sub‑provider (child) using metadata.ownerReferences on the child’s ProviderRevision. The owner reference encodes the parent Provider’s “package identity” as a name that the package manager expects to persist:

```bash
kubectl describe providerrevisions/oracle-provider-family-oci...
```
```
# Sample output
  <TRUNCATED OUTPUT>
  Owner References:
    API Version:           pkg.crossplane.io/v1
    Block Owner Deletion:  true
    Controller:            true
    Kind:                  Provider
    Name:                  oracle-provider-family-oci
    UID:                   ...
```

What can go wrong
- If the family Provider is deleted or reinstalled with a different metadata.name while any sub‑providers or their ProviderRevisions still exist, Crossplane will attempt to satisfy the outstanding owner reference by automatically pulling a Provider with the name encoded in the ownerReferences (from the same registry as the sub‑provider’s image).
- This results in two family Providers trying to coexist (the one you applied and the one auto‑installed to satisfy the ownerRef), which leads to unhealthy/competing ProviderRevisions and confusing state during upgrades.

Typical symptoms
- An unexpected Provider with name - appears after you delete or rename your family Provider.
- providerrevisions stuck in Unhealthy/Inactive with messages about conflicting ownership or multiple controlling owners.
- Repeated reconcile loops pulling a family image you did not specify explicitly.

### Resolving duplicate family providers 

Proceed with clean up of managed resource(s) and providers in order. Refer to the sections: [Delete the managed resource](#delete-the-managed-resource) and [Delete the providers](#delete-the-providers).

After deletion, check for the existence of duplicate family provider by 
```bash
kubectl get providers
```

If exists, delete the duplicated family provider by
```bash
kubectl delete providers/<duplicate-provider-name>
```


## Distributed Database action ordering

Create Insert and ConfigureSharding actions in sequence. Use a fresh Kubernetes
name for each action and a single action per manifest. From this repository, run

```sh
make configure-sharding-after-insert \
  INSERT_MANIFEST=insert.yaml \
  CONFIGURE_MANIFEST=configure-sharding.yaml
```

For namespaced resources, also set `KUBECTL_ARGS="--namespace=my-namespace"`.
The target waits for Insert to be Synced, Ready, and no longer pending before
creating ConfigureSharding. A failed create or wait stops the sequence.
Every subsequent Insert requires another ConfigureSharding action or an explicit
invocation through the main database resource's configure-sharding trigger.

If the wait is interrupted after Insert was accepted, keep the existing Insert
and its submitted manifest. Resume the same sequence without creating another
Insert by adding `RESUME_INSERT=true`:

```sh
make configure-sharding-after-insert \
  INSERT_MANIFEST=insert.yaml \
  CONFIGURE_MANIFEST=configure-sharding.yaml \
  RESUME_INSERT=true
```

Use the same namespace and Kubernetes context as the original run. This checks
that Insert exists and waits for its current Synced, Ready, and actionPending
conditions before creating ConfigureSharding. If ConfigureSharding already
exists, inspect and wait on that action; do not create replacement actions to
retry an interrupted wait. Applying both manifests together does not establish
an ordering dependency between their controllers.

### Distributed Database recovery permissions

Run the provider in an administrator-controlled namespace. For the
`provider-oci-distributeddatabase` package (or the monolithic package), bind this
Role to the ServiceAccount used by the provider pod. Set the namespace in both
objects to the provider pod's namespace and replace `provider-runtime` with the
pod's `spec.serviceAccountName`. Tenant workloads and operators should have no
Secret access in this namespace.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: oci-database-operation-recovery
  namespace: crossplane-system
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["get", "create", "update", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: oci-database-operation-recovery
  namespace: crossplane-system
subjects:
  - kind: ServiceAccount
    name: provider-runtime
    namespace: crossplane-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: oci-database-operation-recovery
```

Both managed resource scopes use this namespace for their recovery journals.
The provider must be able to read its projected ServiceAccount namespace file.
Keep the same provider namespace, ProviderConfig, OCI principal, and endpoint
until the operation settles.

If the provider reports an unknown submission outcome, preserve the resource
and its recovery Secret. Use the resource's events and the OCI work-request ID
to inspect the operation in OCI. If there is no ID, ask an OCI administrator
to correlate the target, caller, and submission time in OCI Audit. For
resources with legacy recovery annotations, have the administrator verify the
outcome before removing those annotations. A replacement resource can submit
the operation again.

For a standalone `AddGdsControlNode` action, keep the original managed resource
while OCI processes the work request. After a controller restart, the provider
checks that work request and the parent database before marking the action
complete. If OCI reports `FAILED` or `CANCELED`, inspect the work request and
the database before creating a new action for an intentional retry.

When a Distributed Database resource is orphaned with an outstanding operation,
the controller releases its Kubernetes finalizer and retains its recovery Secret
in the provider namespace for operator inspection. The Secret name is
`oci-db-recovery-` followed by the first 40 hexadecimal characters of the
SHA-256 digest of the managed resource UID. Record the UID before orphaning the
resource. An administrator can delete the retained Secret after verifying the
operation's outcome in OCI.
