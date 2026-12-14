# Cloud Workload Identity for Agents

By default every AgentRun runs as its own ServiceAccount, `sympozium-run-<run>`, so
its name changes with every run. Cloud workload-identity federation, such as AKS
Workload Identity, trusts one exact subject, `system:serviceaccount:<namespace>:<name>`,
so a federated credential cannot be created in advance for runs that don't exist yet.

An Agent can instead opt in to **one controller-managed ServiceAccount shared by
all of its runs**.

## Enabling it

```yaml
apiVersion: sympozium.ai/v1alpha1
kind: Agent
metadata:
  name: docs-updater
  namespace: sympozium
spec:
  agents:
    default:
      model: gpt-4o
  identity:
    serviceAccount:
      mode: PerAgent          # default: PerRun
      annotations:
        azure.workload.identity/client-id: "<managed-identity-client-id>"
```

`PerRun` stays the default, and `PerAgent` applies only to an Agent that sets it.
`annotations` are allowed only with `PerAgent`. They are applied on top of any
annotations on the namespace's `sympozium-agent` ServiceAccount, and win on conflict.

With `PerAgent`, the controller creates and owns a ServiceAccount named after the Agent:

| Account | Used when |
|---------|-----------|
| `sympozium-agent-<agent>` | The default. The Agent's skills may not use the Kubernetes API to read Secrets |
| `sympozium-trusted-agent-<agent>` | The Agent's SympoziumPolicy sets `skillPolicy.allowSecretAccess: true` |

"Secret access" here means only what a skill's **Kubernetes API token** may do: read
Secrets, `exec` or `attach` into pods, or create pods that mount Secrets. It does not
affect a Secret that Kubernetes injects into a sidecar, such as an `env` entry with
`valueFrom.secretKeyRef`, which works the same under both accounts. You only need
`allowSecretAccess` if a skill calls the Kubernetes API itself to read Secrets. Workload
identity does not need it.

The two accounts are never shared, so a policy change cannot give the restricted account
the trusted account's permissions. The restricted account is covered by the same admission
policy as `sympozium-run-*` accounts, which stops it creating workloads that mount or
read Secrets. A run records the account it uses in `status.serviceAccountName`. If the
Agent's policy changes while a run is still starting, the run fails and you recreate it,
rather than letting it switch accounts.

The account is owned by the Agent, not by any run, so deleting a run leaves it, and the
other runs, in place. It keeps `automountServiceAccountToken: false`: a workload that
needs a token projects one explicitly, as below. If you stop using `PerAgent`, or delete
the Agent, the account and its RBAC are removed.

The controller will not **adopt** an account of that name. If a ServiceAccount (or one
of the Agent's RBAC objects) already exists and the Agent doesn't own it, the run fails
rather than use it. Delete or rename the existing object.

## Permissions

The shared account holds the Agent's own permissions and nothing else: the sidecar RBAC
of the skills in the Agent's `spec.skills` (with the same removal of `secrets`,
`pods/exec` and `pods/attach` unless Secret access is allowed), and the Agent's
`spec.agents.default.lifecycle.rbac`. They are reconciled into Roles and bindings owned
by the Agent, and updated when the Agent changes.

RBAC that a single run would bring is refused at admission, because every concurrent run
shares the account and would inherit it:

- `canaryMode` runs of a `PerAgent` Agent.
- `lifecycle.rbac` on an AgentRun that the Agent does not declare.

## Sub-agents and delegation

- A child created by `spawn_subagents` is another run of the **same** Agent, so it uses
  the same shared account. That keeps a fan-out working: every child can use the same
  federated identity.
- A child created by `delegate_to_persona` runs as its **target** Agent, and uses that
  Agent's identity. If the target is `PerRun`, it gets a per-run account with no federated
  identity. It never receives the delegating Agent's account.

## Example: AKS Workload Identity

An agent that talks to Azure DevOps without a long-lived Personal Access Token. A skill
sidecar projects a token for the shared account, and exchanges it for an Azure DevOps access
token through a user-assigned managed identity.

1. Create a user-assigned managed identity and grant it access in Azure DevOps.
2. Create a federated credential on it for the Agent's account name, which is known in
   advance. Use the cluster's OIDC issuer, the namespace and the Agent name:

    ```bash
    az identity federated-credential create \
      --name docs-updater \
      --identity-name <managed-identity> \
      --resource-group <rg> \
      --issuer "$(az aks show -g <rg> -n <cluster> --query oidcIssuerProfile.issuerUrl -o tsv)" \
      --subject system:serviceaccount:sympozium:sympozium-agent-docs-updater \
      --audiences api://AzureADTokenExchange
    ```

    Use `sympozium-trusted-agent-docs-updater` if the Agent's policy allows Secret access.

3. Set the Agent to `PerAgent` with the managed identity's client ID, as above.
4. Project a token into the skill sidecar that needs it. The pod runs as the Agent's
   account, so the token's subject is the one in the federated credential:

    ```yaml
    apiVersion: sympozium.ai/v1alpha1
    kind: SkillPack
    metadata:
      name: azure-devops
      namespace: sympozium
    spec:
      skills:
        - name: azure-devops
          description: Work with Azure DevOps
          content: Use the az CLI to work with Azure DevOps.
      sidecar:
        image: mcr.microsoft.com/azure-cli:latest
        env:
          - name: AZURE_CLIENT_ID
            value: "<managed-identity-client-id>"
          - name: AZURE_TENANT_ID
            value: "<tenant-id>"
          - name: AZURE_FEDERATED_TOKEN_FILE
            value: /var/run/secrets/azure/tokens/azure-identity-token
          # Sidecars run as a non-root user, so give the az CLI a writable home.
          - name: HOME
            value: /tmp
          - name: AZURE_CONFIG_DIR
            value: /tmp/azcfg
        volumes:
          - name: azure-identity-token
            projected:
              sources:
                - serviceAccountToken:
                    audience: api://AzureADTokenExchange
                    expirationSeconds: 3600
                    path: azure-identity-token
        volumeMounts:
          - name: azure-identity-token
            mountPath: /var/run/secrets/azure/tokens
            readOnly: true
    ```

    Add the skill to the Agent's `spec.skills`. Inside the sidecar, sign in with the
    federated token and request a token for Azure DevOps (resource
    `499b84ac-1321-427f-aa17-267ca6975798`):

    ```bash
    az login --service-principal -u "$AZURE_CLIENT_ID" -t "$AZURE_TENANT_ID" \
      --federated-token "$(cat "$AZURE_FEDERATED_TOKEN_FILE")" --allow-no-subscriptions
    az account get-access-token --resource 499b84ac-1321-427f-aa17-267ca6975798
    ```

    `--allow-no-subscriptions` is needed when the managed identity has no Azure role
    assignment, as is usual for an identity used only for Azure DevOps.

## Security considerations

!!! warning "Who can assume the identity"
    The account name is predictable, and its federated credential trusts that name, not
    any particular run. **Anyone who can create an Agent in the namespace can assume the
    federated cloud identity.** They only need to create an Agent with the federated
    name, for example before the intended Agent exists or after it is deleted, and set
    it to `PerAgent`. Anyone who can create an AgentRun for the Agent can also run as its
    account. Treat permission to create Agents and AgentRuns in the namespace as
    permission to use every federated identity configured there, and scope the managed
    identity's cloud permissions to what the Agent needs.

!!! warning "Concurrent runs share one identity"
    Every run of the Agent holds the same Kubernetes identity at the same time. Every
    sub-agent spawned by a `PerAgent` Agent holds it too, so the number of pods that
    carry the cloud credential scales with the fan-out. Use `PerAgent` only for an Agent
    whose runs you are content to give the same permissions, and keep the default
    (`PerRun`) otherwise.

- Existing Agents are unchanged: `PerRun` isolation remains the default.
- You cannot select an arbitrary existing ServiceAccount; the controller manages the
  account, and refuses to adopt one it does not own.
- The Agent's RBAC is the account's RBAC. It does not accumulate permissions from runs.
