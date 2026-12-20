# Agent Identity: a Stable ServiceAccount per Agent

By default every AgentRun runs as its own ServiceAccount, `sympozium-run-<run>`, so its
name changes with every run. Many systems decide who a workload is from the exact name of
its ServiceAccount, `system:serviceaccount:<namespace>:<name>`. None of them can be set up
in advance for runs that don't exist yet:

- Cloud workload-identity federation, such as AKS Workload Identity, trusts one exact
  subject.
- HashiCorp Vault's Kubernetes auth method binds a role to named ServiceAccounts
  (`bound_service_account_names`).
- Other ServiceAccount-keyed systems, such as a RoleBinding you manage outside Sympozium
  or a service mesh identity, have the same need.

An Agent can instead opt in to **one controller-managed ServiceAccount shared by all of
its runs**. Cloud workload identity is one use of it. Anything that needs a stable
Kubernetes identity for an Agent is another. Only the AKS path in this guide has been
tested end to end.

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
      annotations:            # optional, for systems that read them from the account
        azure.workload.identity/client-id: "<managed-identity-client-id>"
```

`PerRun` stays the default, and `PerAgent` applies only to an Agent that sets it.
`annotations` are allowed only with `PerAgent`. They are applied on top of any
annotations on the namespace's `sympozium-agent` ServiceAccount, and win on conflict.
Some systems read an annotation from the account, such as `azure.workload.identity/client-id`
on AKS. Others, such as Vault's Kubernetes auth, need none.

With `PerAgent`, the controller creates and owns a ServiceAccount named after the Agent.
It exists as soon as the Agent does, before any run:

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

The two accounts never share a Role or a binding, so a policy change cannot give the
restricted account the trusted account's permissions. The restricted account is covered by
the same admission policy as `sympozium-run-*` accounts, which stops it creating workloads
that mount or read Secrets. A run records the account it uses in `status.serviceAccountName`.

When the Agent's policy changes `allowSecretAccess`, the Agent moves to the other account:

- The controller creates the other account with the Agent's permissions, and removes the
  Roles and bindings of the account the Agent left. New runs use the other account.
- A run that is still starting fails, and you recreate it, rather than letting it switch
  accounts.
- A run that is already running keeps its pod and its account, which now has no Kubernetes
  permissions. The account is deleted once no unfinished run uses it. A server-mode run
  does not finish: delete it, and the controller creates a new one on the other account.
- A system that trusts the account by name, such as a federated credential or a Vault
  role, is bound to one of the two names. Bind the other name before you change the policy.

The account is owned by the Agent, not by any run, so deleting a run leaves it, and the
other runs, in place. It keeps `automountServiceAccountToken: false`: a workload that
needs a token projects one explicitly, as described [below](#getting-a-token-into-a-skill).
If you stop using `PerAgent`, or delete the Agent, the account and its RBAC are removed.

The controller will not **adopt** an account of that name. If a ServiceAccount (or one
of the Agent's RBAC objects) already exists and the Agent doesn't own it, the run fails
rather than use it. Delete or rename the existing object. While the account is not the
Agent's, the controller also removes the Agent's Roles and bindings, because a binding
names an account and would otherwise give that account the Agent's permissions. They are
created again once the account is the Agent's.

## Permissions

The shared account holds the Agent's own permissions and nothing else: the sidecar RBAC
of the skills in the Agent's `spec.skills` (with the same removal of `secrets`,
`pods/exec` and `pods/attach` unless Secret access is allowed), and the Agent's
`spec.agents.default.lifecycle.rbac`. They are reconciled into Roles and bindings owned
by the Agent. The controller updates them as soon as the Agent, its SympoziumPolicy or one
of its SkillPacks changes, without waiting for a run: removing a skill, or turning off
`allowSecretAccess`, takes the permission from the account straight away.

A skill whose rules the account cannot hold (for example every core resource, on an Agent
without Secret access) is refused, and the Agent's runs fail until the skill or the policy
is changed. The refused skill gets no Role, including one it had before, and the rest
still applies: the Agent's other skills keep their permissions, and those of a skill the
Agent no longer lists are removed.

What a single run would bring is refused at admission, when the run is created and when
it is updated, because every concurrent run shares the account:

- `canaryMode` runs of a `PerAgent` Agent.
- `lifecycle.rbac` on an AgentRun that the Agent does not declare.
- A SkillPack in an AgentRun's `spec.skills` that is not in the Agent's `spec.skills`. Its
  sidecar would run as the Agent's account without the SkillPack's RBAC. A run may use
  fewer of the Agent's SkillPacks, but no others.

## Sub-agents and delegation

- A child created by `spawn_subagents` is another run of the **same** Agent, so it uses
  the same shared account. That keeps a fan-out working: every child can use the same
  identity.
- A child created by `delegate_to_persona` runs as its **target** Agent, and uses that
  Agent's identity. If the target is `PerRun`, it gets a per-run account with no stable
  identity. It never receives the delegating Agent's account.

## Getting a token into a skill

A `PerAgent` account gives the pod a stable *name*. It does not, by itself, put a token
anywhere a skill can read it. A skill that needs one declares it explicitly, in its own
`sidecar.volumes` and `sidecar.volumeMounts`.

Why it is explicit:

- Sympozium pods set `automountServiceAccountToken: false`. The shared account has no
  token in any container unless a volume projects one.
- Webhooks that inject a token do so for pods carrying a particular label or annotation:
  For example: AKS's workload identity webhook looks for `azure.workload.identity/use: "true"`, or Hashicorp Vault's Agent Injector for `vault.hashicorp.com/agent-inject`. Run pods have a fixed set of labels and no annotations, and an Agent cannot add its own, so these webhooks never act on them.
- A projected `serviceAccountToken` volume is therefore the way to get a token with the
  audience the other system expects.

The volume is not tied to an Agent. The same SkillPack works for any `PerAgent` Agent,
and the token's subject is whichever Agent's account runs the pod. Two skills on one
Agent can declare the same volume. Admission only rejects a volume of the same name with a
different source. Sub-agents of the Agent run the same skills, so they get the same volume.

Keep the token in sidecars. `spec.volumes` on the Agent can also carry a projected volume,
but the Agent's mounts go into the LLM-driven agent container, which should not hold it.

Whether a skill needs a projected volume depends on who performs the login:

| How the integration gets a token | Projected volume in the skill? | On Sympozium run pods |
|----------------------------------|--------------------------------|-----------------------|
| The skill logs in itself: `az`, `curl` or `vault` against Entra ID, Vault, AWS STS | **Yes**, with the audience the other system expects | Works. Tested for AKS |
| A webhook keyed on a pod label or annotation: AKS workload identity webhook, Vault Agent Injector | Not applicable | **Not usable**: run pods cannot carry those labels or annotations |
| A webhook keyed on the ServiceAccount: EKS IRSA or Pod Identity | Possibly none | Not tested with `automountServiceAccountToken: false` pods. Declare the volume yourself unless you have checked |
| A CSI driver such as the Vault CSI provider through Secrets Store | **No**. The driver mints its own short-lived token for the pod's account | Declare the CSI volume instead. Not tested |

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

    Add the skill to the Agent's `spec.skills`. Inside the sidecar, the skill signs in with
    `az login --federated-token`, using the projected token, and then requests an access
    token for Azure DevOps.

## Example: Hshicorp Vault Kubernetes auth

A skill wants to access any resource using a secret . That secret is say placed in Hashicorp Vault , which has kubernetes auth configured . To achieve this a skill sidecar logs in to Vault with a token for the shared account. Bind a Vault role tothe Agent's account name and namespace, and to the audience the sidecar's token will carry:

A rough example looks like below , where you bound the Agent's service account to a specific vault policy using a vault role.

```bash
vault write auth/kubernetes/role/docs-updater \
  bound_service_account_names=sympozium-agent-docs-updater \
  bound_service_account_namespaces=sympozium \
  audience=vault \
  policies=docs-updater \
  ttl=15m
```

Set the Agent to `PerAgent` (no annotations are needed), and have the skill sidecar project
a token with that audience:

```yaml
sidecar:
  image: <image with the vault CLI or curl>
  env:
    - name: VAULT_ADDR
      value: https://vault.example.com:8200
  volumes:
    - name: vault-token
      projected:
        sources:
          - serviceAccountToken:
              audience: vault
              expirationSeconds: 600
              path: token
  volumeMounts:
    - name: vault-token
      mountPath: /var/run/secrets/vault
      readOnly: true
```

Inside the sidecar, you can get a vault token by Posting the vault login url with the serviceaccounts role and its jwt `role=docs-updater
jwt=@/var/run/secrets/vault/token`. Because every run of the Agent,
and every sub-agent, uses the same account, one role covers all of them. 

## Security considerations

!!! warning "Who can assume the identity"
    The account name is predictable, and whatever is bound to it, whether a federated cloud
    credential or a Vault role, trusts that name, not any particular run. **Anyone who can
    create an Agent in the namespace can assume that identity.** They only need to create
    an Agent with the bound name, for example before the intended Agent exists or after it
    is deleted, and set it to `PerAgent`. Anyone who can create an AgentRun for the Agent
    can also run as its account. Treat permission to create Agents and AgentRuns in the
    namespace as permission to use every identity bound to an Agent's account there, and
    scope what that identity may do, in the cloud or in Vault, to what the Agent needs.

!!! warning "Concurrent runs share one identity"
    Every run of the Agent holds the same Kubernetes identity at the same time. Every
    sub-agent spawned by a `PerAgent` Agent holds it too, so the number of pods that
    carry the credential scales with the fan-out. Use `PerAgent` only for an Agent
    whose runs you are content to give the same permissions, and keep the default
    (`PerRun`) otherwise.

- Existing Agents are unchanged: `PerRun` isolation remains the default.
- You cannot select an arbitrary existing ServiceAccount; the controller manages the
  account, and refuses to adopt one it does not own.
- The Agent's RBAC is the account's RBAC. It does not accumulate permissions from runs.
