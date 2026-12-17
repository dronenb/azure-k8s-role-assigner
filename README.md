# azure-k8s-role-assigner

This Kubernetes controller watches for ClusterRoleBindings and RoleBindings, and assigns the referenced groups to one or more Microsoft Entra ID service principals so Entra can emit only the Kubernetes-relevant group claims in tokens.

## Why This Exists

Microsoft Entra (formerly Azure AD) implements distributed claims, but not correctly according to the OIDC specification. When using structured authentication with Kubernetes (via OIDC), if a user is in more than 200 groups, Microsoft Entra will not return all groups in the JWT token. Instead, it returns an `_claim_names` and `_claim_sources` reference that points to a Microsoft Graph API endpoint.

Unfortunately, the Kubernetes API server does not support resolving these distributed claims, since Microsoft's implementation doesn't follow the spec correctly (see <https://github.com/kubernetes/kubernetes/issues/62920> and <https://github.com/argoproj/argo-cd/issues/7127>), which means users with more than 200 group memberships effectively lose all their group-based RBAC permissions in Kubernetes.

This controller works around this limitation by:

1. Monitoring all RoleBindings and ClusterRoleBindings in your cluster
2. Ensuring each referenced group exists in Microsoft Entra ID by group Object ID
3. Explicitly assigning those groups to your cluster authentication service principal(s) using a configured app role
4. When the cluster authentication app is configured for application-group claims, Entra filters token groups to those assigned to the app, keeping the count below 200

The controller can also reconcile Argo CD RBAC groups into a separate Argo CD app registration. This is useful for filtering Argo CD group claims until a supported Argo CD/OpenShift GitOps release includes Microsoft Entra group-overage handling, and for future Argo CD API access patterns where service principals need group-based authorization.

## How It Works

The controller operates as follows:

1. **Watches Kubernetes RBAC**: Monitors all `RoleBinding` and `ClusterRoleBinding` resources across all namespaces
2. **Extracts Group IDs**: Reads each `Group` subject `name` as an Azure group Object ID
3. **Validates in Azure**: Looks up each group in Microsoft Entra ID by that Object ID
4. **Assigns to Service Principals**: Creates app role assignments between the groups and your configured service principal(s)
5. **Result**: Entra knows which groups are relevant for your Kubernetes authentication app and can include only those groups in the JWT token

When Argo CD reconciliation is enabled, the controller watches configured `ArgoCD` resources and reconciles each resource's namespace-local `argocd-rbac-cm` ConfigMap and, when available, same-namespace `AppProject` resources. It reads UUID group references from `policy.csv` `g` lines and `spec.roles[].groups[]`, validates them in Entra ID, and assigns them to the Argo CD service principal/app role target configured for that ArgoCD resource.

For detailed reconciliation behavior (read-only Kubernetes RBAC, no finalizers, conflict handling, cleanup guarantees, and RBAC escalation semantics), see [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Prerequisites

- A Kubernetes cluster (v1.27+)
- Microsoft Entra ID tenant with appropriate permissions
- Microsoft Entra ID app registration(s) used for Kubernetes OIDC authentication
- Cluster authentication app registration(s) configured to emit assigned application groups, with an app role available for group assignment
- App registration for the controller with the following:
  - **Owner** of the app registration(s) used for Kubernetes OIDC authentication
  - `Application.ReadWrite.OwnedBy` permission (to manage applications it owns)
  - `GroupMember.Read.All` permission (to confirm referenced groups exist). Older versions of this documentation asked for `Group.Read.All`; that broader permission is not needed and can be revoked once `GroupMember.Read.All` is consented.

**Authentication Options:**

- **Recommended**: Azure Workload Identity with AKS (requires OIDC issuer and Workload Identity webhook)
- **Alternative**: Manual Workload Identity setup with federated credentials (requires OIDC issuer, no webhook needed)
- **Alternative**: Client Secret authentication (works anywhere, less secure)
- **Alternative**: Azure Managed Identity (for Azure VMs/VMSS)

**Important**: The controller's app registration must be set as an owner of the cluster authentication app registration(s). This allows it to manage group assignments with only the `Application.ReadWrite.OwnedBy` permission instead of requiring broader `Application.ReadWrite.All` permissions.

## Installation

### 1. Configure Azure Workload Identity

Configure the Helm values for the controller ServiceAccount annotation and required environment variables. The chart defaults include placeholders that must be replaced for a real cluster.

**ServiceAccount annotation (required for Workload Identity):**

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  annotations:
    azure.workload.identity/client-id: "<CONTROLLER_CLIENT_ID>"
```

**Environment variables in the deployment:**

- `AZURE_SERVICE_PRINCIPALS`: Comma-separated list of Object IDs (not client IDs) of the service principals used for Kubernetes OIDC authentication
- `AZURE_APP_ROLE_ID`: App role ID on the cluster authentication app to assign groups to
- `AZURE_TENANT_ID`: Your Microsoft Entra tenant ID
- `AZURE_CLIENT_ID`: Automatically injected by Azure Workload Identity webhook from the ServiceAccount annotation. If not using Workload Identity, uncomment and set manually.
- `AZURE_CLIENT_SECRET`: (Optional) Only needed if using client secret authentication instead of Workload Identity
- `AZURE_FEDERATED_TOKEN_FILE`: Path to federated token file for Workload Identity (default: `/var/run/secrets/azure/tokens/azure-identity-token`)
- `AZURE_TOKEN_CREDENTIALS`: (Optional) Set to `prod` in production to disable Azure CLI, Azure Dev CLI, and Azure PowerShell authentication methods

**Finding Service Principal Object IDs:**

```bash
az ad sp show --id <CLIENT_ID> --query id -o tsv
```

**Finding the app role ID:**

```bash
az ad app show --id <CLUSTER_AUTH_APP_ID> \
  --query "appRoles[?value=='Cluster.Access'].id | [0]" -o tsv
```

**Setting up Workload Identity:**

```bash
# Create federated credential for the controller's app registration
az ad app federated-credential create \
  --id <CONTROLLER_APP_OBJECT_ID> \
  --parameters '{
    "name": "azure-k8s-role-assigner",
    "issuer": "<AKS_OIDC_ISSUER_URL>",
    "subject": "system:serviceaccount:azure-k8s-role-assigner:azure-k8s-role-assigner",
    "audiences": ["api://AzureADTokenExchange"]
  }'
```

**Setting up ownership**: Ensure the controller's app registration owns the cluster authentication app registration(s):

```bash
# Get the controller app's service principal object ID
CONTROLLER_SP_ID=$(az ad sp show --id <CONTROLLER_CLIENT_ID> --query id -o tsv)

# Add it as owner of the cluster auth app registration
az ad app owner add --id <CLUSTER_AUTH_APP_ID> --owner-object-id $CONTROLLER_SP_ID
```

### 2. Deploy the Controller

```bash
helm upgrade --install azure-k8s-role-assigner charts/azure-k8s-role-assigner \
  --namespace azure-k8s-role-assigner \
  --create-namespace \
  --set-string serviceAccount.annotations.azure\.workload\.identity/client-id=<CONTROLLER_CLIENT_ID> \
  --set-literal azure.servicePrincipals=<CLUSTER_AUTH_SP_OBJECT_ID> \
  --set-string azure.appRoleId=<CLUSTER_AUTH_APP_ROLE_ID> \
  --set-string azure.tenantId=<TENANT_ID>
```

The chart sets resource requests and limits by default:

```yaml
resources:
  requests:
    cpu: 100m
    memory: 128Mi
    ephemeral-storage: 100Mi
  limits:
    cpu: 500m
    memory: 256Mi
    ephemeral-storage: 200Mi
```

The deployment includes comprehensive security hardening:

- **Recommended labels**: Helm renders `app.kubernetes.io/*` labels on all chart-managed objects
- **Pod Security Standards**: Namespace enforces the `restricted` profile
- **Read-only root filesystem**: Container filesystem is immutable
- **Non-root user**: Runs as UID/GID 65532
- **Dropped capabilities**: All Linux capabilities dropped
- **No privilege escalation**: `allowPrivilegeEscalation: false`
- **Seccomp**: RuntimeDefault seccomp profile applied
- **Resource bounds**: CPU, memory, and ephemeral storage requests/limits are set by default
- **Scoped token use**: Service account token mounting is enabled for Workload Identity; the federated token is projected with the `api://AzureADTokenExchange` audience
- **PodDisruptionBudget**: Enabled by default with `minAvailable: 1`
- **NetworkPolicy**: Enabled by default and denies ingress unless `networkPolicy.ingress.from` is configured for your metrics scraper

**High Availability:**

- **Leader election**: Enabled by default with `--leader-elect` flag
- **Multiple replicas**: Configured with 2 replicas for high availability
- Only one replica actively reconciles resources at a time; others are on standby
- Automatic failover if the leader pod fails
- You can scale to more replicas by adjusting `spec.replicas` in the deployment

### 3. Using Azure Workload Identity (Recommended for AKS)

The deployment is pre-configured for Azure Workload Identity:

1. **Ensure Azure Workload Identity is enabled on your AKS cluster:**

   ```bash
   # Check if Workload Identity is enabled
   az aks show --resource-group <RG_NAME> --name <CLUSTER_NAME> --query "oidcIssuerProfile.enabled"

   # Enable if not already enabled
   az aks update --resource-group <RG_NAME> --name <CLUSTER_NAME> --enable-oidc-issuer --enable-workload-identity
   ```

2. Update the `azure.workload.identity/client-id` annotation on the ServiceAccount with your controller's client ID
3. The pod template already has the `azure.workload.identity/use: "true"` label
4. The Azure Workload Identity webhook will automatically inject:
   - `AZURE_CLIENT_ID` environment variable
   - `AZURE_TENANT_ID` environment variable (if not already set)
   - Service account token volume mount
5. No `AZURE_CLIENT_SECRET` is needed
6. Ensure federated credentials are configured (see step 1 above)

### 4. Without Azure Workload Identity Webhook

If you're running on a cluster without the Azure Workload Identity webhook installed (non-AKS, self-managed cluster, or Workload Identity not enabled):

#### Option A: Manual Workload Identity Setup (Federated Credentials)

If your cluster has OIDC issuer configured but the webhook is not installed:

1. Keep the federated credential configuration from step 1
2. Manually configure the Workload Identity values in the Helm chart:

   ```yaml
   azure:
     clientId: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
     tenantId: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
     federatedTokenFile: /var/run/secrets/azure/tokens/azure-identity-token
   ```

3. Ensure the service account token volume is mounted (already configured)
4. Remove or ignore the ServiceAccount annotation and pod label (they won't do anything without the webhook)

#### Option B: Client Secret Authentication

If you cannot use federated credentials at all:

1. Remove or ignore the ServiceAccount annotation: `azure.workload.identity/client-id`
2. Remove or ignore the pod label: `azure.workload.identity/use: "true"`
3. Set these Helm values:

   ```yaml
   azure:
     clientId: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
     clientSecret: your-client-secret
     tenantId: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
     federatedTokenFile: ""
   ```

4. Remove the `AZURE_FEDERATED_TOKEN_FILE` environment variable
5. Remove the azure-identity-token volume and volume mount (not needed for client secret auth)

#### Option C: Managed Identity (Azure VMs/VMSS)

If running on Azure VMs or VMSS with managed identity assigned:

1. Assign a user-assigned or system-assigned managed identity to your nodes
2. Grant the managed identity the required permissions
3. Remove or ignore the ServiceAccount annotation and pod label
4. Set the managed identity selector if you are using a user-assigned identity:

   ```yaml
   env:
     - name: AZURE_CLIENT_ID # Only needed for user-assigned managed identity
       value: "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"
   ```

5. DefaultAzureCredential will automatically detect and use the managed identity

## Configuration

### Environment Variables

The controller supports the following environment variables, normally set by the Helm chart values:

- **`AZURE_SERVICE_PRINCIPALS`** (required): Comma-separated list of Microsoft Entra service principal Object IDs
- **`AZURE_APP_ROLE_ID`** (required): App role ID on the cluster authentication app used when creating group assignments
- **`AZURE_TENANT_ID`** (required): Microsoft Entra tenant ID
- **`AZURE_CLIENT_ID`** (auto-injected by Workload Identity): Client ID of the controller's app registration. When using Workload Identity, this is automatically injected from the ServiceAccount annotation. For client secret auth, set manually.
- **`AZURE_CLIENT_SECRET`** (optional): Client secret (only if not using Workload Identity)
- **`AZURE_FEDERATED_TOKEN_FILE`** (optional): Path to federated token file for Workload Identity
- **`AZURE_TOKEN_CREDENTIALS`** (recommended for production): Set to `prod` to disable Azure CLI, Azure Dev CLI, and Azure PowerShell authentication methods
- **`ARGOCD_ENABLED`** (optional): Set to `true` to enable Argo CD group reconciliation
- **`ARGOCD_INSTANCES_FILE`** (optional): Path to a mounted YAML (or JSON) file describing Argo CD instances. Takes precedence over `ARGOCD_INSTANCES`. Preferred over the JSON env var below — see [Argo CD Reconciliation](#argo-cd-reconciliation).
- **`ARGOCD_INSTANCES`** (optional, deprecated): JSON array of Argo CD instances. Each instance identifies an `ArgoCD` custom resource and Azure assignment target. Prefer `ARGOCD_INSTANCES_FILE`; kept for backwards compatibility.
- **`ARGOCD_RESOURCE_NAMESPACE`** (optional): Namespace containing the single ArgoCD resource when neither `ARGOCD_INSTANCES_FILE` nor `ARGOCD_INSTANCES` is set (default: `argocd`)
- **`ARGOCD_RESOURCE_NAME`** (optional): Single ArgoCD resource name when neither `ARGOCD_INSTANCES_FILE` nor `ARGOCD_INSTANCES` is set. When set, the controller only reconciles while that resource exists.
- **`ARGOCD_RBAC_CONFIGMAP_NAME`** (optional): Argo CD RBAC ConfigMap name (default: `argocd-rbac-cm`)
- **`ARGOCD_APPPROJECTS_ENABLED`** (optional): Set to `false` to disable AppProject discovery (default: enabled when Argo CD reconciliation is enabled)
- **`ARGOCD_AZURE_SERVICE_PRINCIPALS`** (required when Argo CD reconciliation is enabled): Comma-separated list of Argo CD service principal Object IDs
- **`ARGOCD_AZURE_APP_ROLE_ID`** (required when Argo CD reconciliation is enabled): App role ID on the Argo CD app registration used when creating group assignments
- **`http_proxy`**, **`https_proxy`**, **`no_proxy`** (optional): Proxy settings for outbound controller traffic, set by the Helm chart `proxy` values

### Argo CD Reconciliation

Argo CD reconciliation is opt-in and uses a separate Azure assignment target from Kubernetes RBAC reconciliation:

```yaml
argocd:
  enabled: true
  resource:
    namespace: argocd
    name: argocd
  rbacConfigMap:
    name: argocd-rbac-cm
  appProjects:
    enabled: true
  azure:
    servicePrincipals: <ARGOCD_SP_OBJECT_ID>
    appRoleId: <ARGOCD_APP_ROLE_ID>
```

For multiple Argo CD installations, configure one instance per `ArgoCD` custom resource. The controller reads each instance's `argocd-rbac-cm` and same-namespace `AppProject` resources from the ArgoCD resource namespace, then reconciles those groups only to that instance's Azure target:

```yaml
argocd:
  enabled: true
  instances:
    - name: platform
      resource:
        namespace: argocd-platform
        name: platform
      rbacConfigMap:
        name: argocd-rbac-cm
      appProjects:
        enabled: true
      azure:
        servicePrincipals: <PLATFORM_ARGOCD_SP_OBJECT_ID>
        appRoleId: <PLATFORM_ARGOCD_APP_ROLE_ID>
    - name: tenant-a
      resource:
        namespace: argocd-tenant-a
        name: tenant-a
      rbacConfigMap:
        name: argocd-rbac-cm
      appProjects:
        enabled: true
      azure:
        servicePrincipals: <TENANT_A_ARGOCD_SP_OBJECT_ID>
        appRoleId: <TENANT_A_ARGOCD_APP_ROLE_ID>
```

The `instances` field above is rendered by the Helm chart as a single escaped-JSON `ARGOCD_INSTANCES` env var, which is hard to author, diff, and review, especially when every instance repeats the same `azure` and `rbacConfigMap` settings. Prefer `argocd.config`, which the chart instead renders as a mounted YAML file (`ARGOCD_INSTANCES_FILE`, backed by a `ConfigMap`). It supports a `defaults` block applied to every entry in `instances`, so the common case of several instances sharing one Azure target collapses to a list of namespaces:

```yaml
argocd:
  enabled: true
  config:
    defaults:
      resource:
        name: argocd
      rbacConfigMap:
        name: argocd-rbac-cm
      appProjects:
        enabled: true
      azure:
        servicePrincipals: <ARGOCD_SP_OBJECT_ID>
        appRoleId: <ARGOCD_APP_ROLE_ID>
    instances:
      - resource:
          namespace: argocd-platform
      - resource:
          namespace: argocd-tenant-a
      - name: tenant-b
        resource:
          namespace: argocd-tenant-b
        azure:
          servicePrincipals: <TENANT_B_ARGOCD_SP_OBJECT_ID>
          appRoleId: <TENANT_B_ARGOCD_APP_ROLE_ID>
```

Each entry in `instances` only needs to set the fields that differ from `defaults`; any field it does set (including `name`) overrides the default. `argocd.config` takes precedence over `argocd.instances` and the discrete `argocd.resource` / `argocd.rbacConfigMap` / `argocd.appProjects` / `argocd.azure` fields when set. Outside Helm, point the controller at an equivalent file directly with `ARGOCD_INSTANCES_FILE=/path/to/config.yaml`; the file accepts either the `defaults`/`instances` shape above or a plain YAML/JSON array matching the legacy `ARGOCD_INSTANCES` schema.

For example, if the Operator manages two Argo CD instances and one of them allows `Application` resources in team namespaces, the important alignment is:

```yaml
apiVersion: argoproj.io/v1beta1
kind: ArgoCD
metadata:
  name: platform
  namespace: argocd-platform
spec:
  sourceNamespaces:
    - team-*
    - /^apps-[a-z0-9-]+$/
---
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: team-project
  namespace: argocd-platform
spec:
  sourceNamespaces:
    - team-a
  roles:
    - name: deployer
      groups:
        - 00000000-0000-0000-0000-000000000000
```

```yaml
argocd:
  enabled: true
  instances:
    - name: platform
      resource:
        namespace: argocd-platform
        name: platform
      azure:
        servicePrincipals: <PLATFORM_ARGOCD_SP_OBJECT_ID>
        appRoleId: <PLATFORM_ARGOCD_APP_ROLE_ID>
    - name: tenant-a
      resource:
        namespace: argocd-tenant-a
        name: tenant-a
      azure:
        servicePrincipals: <TENANT_A_ARGOCD_SP_OBJECT_ID>
        appRoleId: <TENANT_A_ARGOCD_APP_ROLE_ID>
```

The `team-project` group above is reconciled to the `platform` Azure target because the `AppProject` is in `argocd-platform`, the namespace of the `platform` `ArgoCD` resource. The `team-*` and regex entries control where `Application` resources may be created; they do not move `AppProject` discovery into those namespaces.

Only UUID-shaped group identifiers are processed. Non-UUID subjects such as `role:admin`, users, email addresses, and display-name aliases are ignored.

For Argo CD's `Applications in any namespace` feature, `spec.sourceNamespaces` on the `ArgoCD` resource controls where `Application` resources may live, and `spec.sourceNamespaces` on an `AppProject` controls which application namespaces may use that project. `AppProject` resources themselves remain in the Argo CD control-plane namespace, so this controller reads AppProject RBAC groups from the configured ArgoCD resource namespace only. It does not scan the application source namespaces for AppProjects.

The AppProject watcher is tolerant of clusters without the `argoproj.io` AppProject CRD. If the CRD is absent, the controller continues reconciling `argocd-rbac-cm` only.

### Command-line Flags

- `--metrics-bind-address`: Address for metrics endpoint (default: `:8080`)
- `--health-probe-bind-address`: Address for health probes (default: `:8081`)
- `--leader-elect`: Enable leader election for high availability (enabled by default in the deployment)
- `--resync-period`: Interval for periodic full-state reconciliation (default: `10m`)
- `--zap-log-level`: Log level. `info` (default) logs only real Azure changes and failures. `1` adds a summary per reconcile pass. `2` adds every binding examined.

### Logging

At the default `info` level the controller is quiet: it logs startup, configuration, and each Azure assignment or removal it actually performs, successful or failed. A pass where Azure already matches the bindings logs nothing. Raise verbosity with `logging.level` in the Helm chart (`--zap-log-level`):

| Level | What you get |
| ----- | ------------ |
| `info` | Startup, real Azure writes and failures only |
| `1` | One summary per pass: desired, actual, assigned and removed counts, plus groups skipped because they were already assigned |
| `2` | Every binding examined, each group reference found, and ignored bindings and groups |

`logging.development: true` (`--zap-devel`) switches to the human-readable console encoder; the default is structured JSON.

## Development

### Development Prerequisites

- Go version from [go.mod](go.mod)
- [Task](https://taskfile.dev/) v3+
- [ko](https://ko.build/) for image builds
- [Helm](https://helm.sh/) for Kubernetes deployment
- kubectl
- Access to a Kubernetes cluster

For detailed testing instructions with kind and Microsoft Entra setup, see [TESTING.md](TESTING.md).

### Building

```bash
# Build the binary
task build

# Run locally (requires kubeconfig)
task run

# Run tests
task test

# Build an OCI image tarball with ko
task build-image IMG=your-registry/azure-k8s-role-assigner TAG=tag IMG_TARBALL=image.tar

# Deploy the Helm chart to the current kubeconfig context
task deploy
```

Run `task --list` for the full set of development, kind, e2e, and release helper tasks.

### Running Locally

To run the controller locally against your cluster:

1. Set up your Azure credentials:

```bash
export AZURE_TENANT_ID="your-tenant-id"
export AZURE_CLIENT_ID="your-client-id"
export AZURE_CLIENT_SECRET="your-client-secret"
export AZURE_SERVICE_PRINCIPALS="sp-object-id-1,sp-object-id-2"
export AZURE_APP_ROLE_ID="cluster-auth-app-role-id"
```

1. Run the controller:

```bash
task run
```

## Monitoring

The controller exposes metrics on port 8080 at `/metrics` in Prometheus format. Health and readiness probes are available at `/healthz` and `/readyz` on port 8081.

In addition to controller-runtime's baseline metrics, the controller exports low-cardinality metrics for:

- Reconcile health: `azure_k8s_role_assigner_reconcile_total`, `azure_k8s_role_assigner_reconcile_duration_seconds`, and `azure_k8s_role_assigner_last_successful_reconcile_timestamp_seconds`
- Assignment convergence: `azure_k8s_role_assigner_reconcile_groups_desired`, `azure_k8s_role_assigner_reconcile_groups_actual`, `azure_k8s_role_assigner_reconcile_groups_ensured`, and `azure_k8s_role_assigner_reconcile_groups_to_remove`
- RBAC input quality: `azure_k8s_role_assigner_group_candidates_total` and `azure_k8s_role_assigner_invalid_group_subjects_total`
- Microsoft Graph behavior: `azure_k8s_role_assigner_azure_requests_total`, `azure_k8s_role_assigner_azure_request_duration_seconds`, `azure_k8s_role_assigner_assignment_operations_total`, and `azure_k8s_role_assigner_auth_failures_total`
- Group cache behavior: `azure_k8s_role_assigner_group_cache_entries` and `azure_k8s_role_assigner_group_cache_requests_total`

The Helm chart in [charts/azure-k8s-role-assigner](charts/azure-k8s-role-assigner) can optionally render a Prometheus Operator `PodMonitor`. It is disabled by default:

```bash
helm template azure-k8s-role-assigner charts/azure-k8s-role-assigner \
  --set podMonitor.enabled=true
```

If you enable `PodMonitor`, configure `networkPolicy.ingress.from` to allow your Prometheus pods to scrape the `metrics` port.

## Troubleshooting

### Groups Not Being Assigned

1. Check controller logs: `kubectl logs -n azure-k8s-role-assigner deployment/azure-k8s-role-assigner`
2. Verify the referenced Azure group Object ID exists: `az ad group show --group <GROUP_OBJECT_ID>`
3. Ensure each `RoleBinding`/`ClusterRoleBinding` `subjects[].name` for `kind: Group` is the Azure group Object ID (UUID), not display name
4. Ensure the controller's app registration is an owner of the cluster auth app registration(s)
5. Ensure the controller's identity has the required Graph API permissions (`Application.ReadWrite.OwnedBy` and `GroupMember.Read.All`)
6. Verify the service principal Object IDs are correct (not client IDs)
7. Verify `AZURE_APP_ROLE_ID` is set to an app role ID from the cluster authentication app registration

### Authentication Errors

1. Verify the `azure.workload.identity/client-id` annotation on the ServiceAccount matches your controller's client ID
2. Check that federated credentials are configured correctly for the controller's app registration
3. Ensure the controller's app registration has the required Graph API permissions (`Application.ReadWrite.OwnedBy` and `GroupMember.Read.All`)
4. Verify the `AZURE_CLIENT_ID` environment variable is being injected (check pod env): `kubectl get pod -n azure-k8s-role-assigner -l app=azure-k8s-role-assigner -o jsonpath='{.items[0].spec.containers[0].env}'`
5. For client secret auth, verify credentials are set correctly in the deployment's environment variables
6. Ensure the controller's app registration owns the cluster auth app registration(s)

**If the Workload Identity webhook is not working:**

- Check if the webhook is installed: `kubectl get mutatingwebhookconfiguration azure-wi-webhook-mutating-webhook-configuration`
- Verify Workload Identity is enabled on AKS: `az aks show -g <RG> -n <CLUSTER> --query "oidcIssuerProfile.enabled"`
- If webhook is not available, manually set `AZURE_CLIENT_ID` in the deployment (see section 4 in Installation)
- For manual Workload Identity setup, ensure the service account token volume is correctly mounted at `/var/run/secrets/azure/tokens/azure-identity-token`
- Check the OIDC issuer URL matches the federated credential configuration

### Controller Not Starting

1. Check that the namespace exists: `kubectl get namespace azure-k8s-role-assigner`
2. Verify environment variables are set correctly: `kubectl describe pod -n azure-k8s-role-assigner -l app=azure-k8s-role-assigner`
3. Check for RBAC issues: `kubectl get clusterrolebinding azure-k8s-role-assigner`
4. Review pod logs for configuration errors: `kubectl logs -n azure-k8s-role-assigner -l app=azure-k8s-role-assigner`

## Testing

For a complete testing guide including setting up Microsoft Entra app registrations, configuring kind with OIDC authentication, and verifying the controller functionality, see [TESTING.md](TESTING.md).

## Terraform Limited-Privilege Consent

To let Terraform grant only the required Microsoft Graph application permissions for this controller (without making Terraform a tenant admin), see [docs/TERRAFORM_LIMITED_CONSENT.md](docs/TERRAFORM_LIMITED_CONSENT.md).

## License

See [LICENSE](LICENSE) file for details.

## Contributing

Contributions are welcome! Please open an issue or pull request.
