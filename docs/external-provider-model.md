# ExternalProvider and ExternalModel CRDs

This document describes the two-resource CRD architecture introduced for multi-provider
external model serving.

## Overview

The platform exposes two custom resources:

| Resource | Purpose |
|----------|---------|
| `ExternalProvider` | Provider account — endpoint, auth credentials, shared config |
| `ExternalModel` | Client-facing model — maps a model name to one or more providers |

This separation allows:
- **Credential rotation** as a single operation (update the ExternalProvider Secret)
- **Multi-provider traffic splitting** — one model served by multiple providers with weighted selection
- **Explicit API format selection** — declare which translation the gateway applies
- **Path placeholder substitution** — parameterize provider-specific URL paths via config

## Shared inference API schema

`ai-gateway-controller` owns the inference API; see its
[schema extension design](https://github.com/opendatahub-io/ai-gateway-controller/blob/main/DESIGN.md#inference-api-schema-extension).
This repo keeps a local type mirror, following
[ADR D2](https://github.com/opendatahub-io/architecture-decision-records/pull/165).
The [schema fixture](../api/inference/v1alpha1/testdata/README.md) describes how
to synchronize it. IPP does not serve the new gateway attachments: those are
served by `ai-gateway-controller` regardless of the model namespace, and IPP
skips them entirely (no routes, no data-plane mapping, no status writes). The
ExternalModel controller also skips a model `ai-gateway-controller` serves
through its own Praxis tenant, which carries its
`inference.opendatahub.io/external-model-cleanup` finalizer: the default
tenant's IPP serves every namespace, including those of tenants on Praxis.
`ai-gateway-controller` adds the finalizer once it serves the model, when the
tenant's handoff to Praxis is steady and its AITenant is ready, and removes it
when the tenant selects IPP again. IPP therefore keeps serving a tenant whose
migration is blocked, and may still claim the models of a Praxis tenant that
is not ready yet.
A model whose provider references are all cross-namespace cannot be served by
IPP — `ai-gateway-controller` skips cross-namespace references too, and in
namespaces selecting IPP it never writes model status, so IPP stays the status
owner: IPP withdraws its route and reports the model Failed
("cross-namespace reference not supported"). A model that references providers
in both its own and another namespace keeps serving through its local
references, with the foreign reference skipped.

## ExternalProvider

An ExternalProvider represents a single provider account or endpoint. Multiple ExternalModels
can reference the same ExternalProvider.

```yaml
apiVersion: inference.opendatahub.io/v1alpha1
kind: ExternalProvider
metadata:
  name: my-anthropic
  namespace: llm
spec:
  provider: anthropic          # freeform label — no enum validation, used for logging
                               # and auth header defaults (e.g. anthropic → x-api-key)
  endpoint: api.anthropic.com  # must be a DNS hostname, not a bare IP
  auth:
    type: apikey               # apikey | sigv4 | oauth2 | none
    secretRef:
      name: anthropic-key      # K8s Secret in the same namespace
  config:                      # optional key-value pairs for path placeholders
    # example: project: my-gcp-project
```

### Port and TLS annotations

By default, the reconciler creates Istio networking resources with port 443 and TLS mode
`SIMPLE`. To connect to backends on a different port or over plain HTTP, set these
annotations on the ExternalProvider:

| Annotation | Default | Description |
|------------|---------|-------------|
| `inference.opendatahub.io/port` | `443` | Backend port (1–65535) |
| `inference.opendatahub.io/tls` | `"true"` | TLS origination — `"true"` (SIMPLE) or `"false"` (DISABLE) |

```yaml
apiVersion: inference.opendatahub.io/v1alpha1
kind: ExternalProvider
metadata:
  name: my-vllm
  namespace: llm
  annotations:
    inference.opendatahub.io/port: "8080"
    inference.opendatahub.io/tls: "false"
spec:
  provider: openai
  endpoint: vllm.internal.svc
  auth:
    type: oauth2
    secretRef:
      name: vllm-sa
```

> **Note:** Disabling TLS is not allowed with `apikey` or `sigv4` auth types.
> Plaintext transport would expose credentials to network observers (CWE-319).
> Use `oauth2` auth when connecting to internal backends over plain HTTP.

When TLS is disabled, the ServiceEntry protocol switches from HTTPS to HTTP and the
DestinationRule TLS mode changes from `SIMPLE` to `DISABLE`.

Legacy `maas.opendatahub.io/port` and `maas.opendatahub.io/tls` annotations on the
old `maas.opendatahub.io/v1alpha1 ExternalModel` CRD are automatically forwarded
to the new annotation keys during migration.

### Auth types

| Type | Description | Secret fields |
|------|-------------|--------------|
| `apikey` | HTTP header auth (API key) | `api-key` |
| `sigv4` | AWS SigV4 request signing | `aws-access-key-id`, `aws-secret-access-key`, `aws-session-token` (optional) |
| `oauth2` | GCP service account → OAuth2 Bearer token | `gcp-service-account-json` |

### Credential Secret

The Secret **must** carry the label `inference.llm-d.ai/ipp-managed: "true"` or the
credential store will ignore it and every request fails with `authType credentials not found`.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: anthropic-key
  namespace: llm
  labels:
    inference.llm-d.ai/ipp-managed: "true"
type: Opaque
stringData:
  api-key: sk-ant-...
```

### Status

```bash
kubectl get externalproviders my-anthropic -n llm -o jsonpath='{.status.phase}'
# Ready | Failed | Pending
```

### Ownership and AIGC handoff

Provider status and transport ownership follow the serving dataplane of the
namespace.
`ai-gateway-controller` (AIGC) serves Praxis namespaces and claims every
ExternalProvider there by adding its
`inference.opendatahub.io/external-provider-cleanup` finalizer — before its
tenant gates, so the claim is present from the first reconcile, including in
namespaces with no `MaasTenantConfig`. IPP defers to that claim: while the
finalizer is present it writes no provider status, removes any transport it
created for the provider (label-gated to its own objects), and creates
nothing new. When the namespace selects IPP again, AIGC releases the
finalizer and IPP's provider watch resumes full reconciliation, so selection
changes converge without manual intervention.

This is the namespace-level rule and takes precedence over the older
reference-shape suppression (status writes suppressed when only AGC-managed
models reference the provider, while transport is still reconciled), which
remains as a fallback for deployments where AIGC does not run.

IPP uses the provider's name and namespace for its Service, ServiceEntry and
DestinationRule. It updates or removes an existing resource only if it has
the label `app.kubernetes.io/managed-by=ipp-external-provider-reconciler`
and no other controller owns it. When IPP detects a name conflict during
reconciliation, it leaves the resource unchanged and retries automatically.
If IPP manages provider status, the `Ready` condition becomes `False` with
reason `ReconcileFailed`. To keep the existing resource, choose a distinct
name for the provider.

## ExternalModel

An ExternalModel defines the client-facing model name and binds it to one or more
ExternalProviders. Clients use the model name in their inference requests; the gateway
resolves the provider and performs translation transparently.

```yaml
apiVersion: inference.opendatahub.io/v1alpha1
kind: ExternalModel
metadata:
  name: claude
  namespace: llm
spec:
  # modelName: claude-sonnet  # coming in a future release — defaults to metadata.name
                              # use when the desired name isn't a valid k8s name
  externalProviderRefs:
    - ref:
        name: my-anthropic    # ExternalProvider in the same namespace
      targetModel: claude-sonnet-4-20250514   # provider-side model name
      apiFormat: messages     # openai-chat | messages | vertex-messages
      path: /v1/messages      # outgoing :path — supports {key} placeholders
      weight: 1               # optional, 1–100 (default: 1)
      config: {}              # optional, overrides provider config for this binding
      auth: {}                # optional, overrides provider auth for this binding
```

### `spec.modelName` (upcoming)

A future release will add `spec.modelName` to decouple the client-facing model name from
`metadata.name`. This is useful when the desired name contains characters not allowed in
Kubernetes resource names (dots, uppercase letters, colons, slashes). Until then, clients
use `metadata.name` as the model name.

### `apiFormat`

Controls which translator the gateway applies:

| `apiFormat` | Input format | Translation |
|-------------|-------------|-------------|
| `openai-chat` | OpenAI Chat Completions | Path rewrite only (same format) |
| `messages` | Anthropic Messages API | OpenAI → Anthropic body conversion |
| `vertex-messages` | Vertex AI Anthropic | OpenAI → Anthropic + Vertex-specific adjustments |

> **The OpenAI Responses API (`/v1/responses`) is not supported for external models.**
> No translator is registered for it, so a request routed to it fails with
> `unsupported format combination`. Use `openai-chat` (Chat Completions) instead.
> These three values are the only supported `apiFormat` inputs today.

### `path` and config placeholders

The `path` field sets the outgoing `:path` pseudo-header. It supports `{key}` placeholders
that are resolved from the merged config (provider config + model config override):

```yaml
# Provider config:
config:
  project: my-gcp-project
  location: us-central1

# Model path:
path: /v1/projects/{project}/locations/{location}/publishers/anthropic/models/{model}:rawPredict
#                  ^^^^^^^^             ^^^^^^^^^^                                ^^^^^^^ 
# {project} and {location} from config, {model} is reserved → resolves to targetModel
```

The `{model}` placeholder is reserved and auto-resolves to `targetModel` without requiring
a config entry. An explicit `model` key in config takes precedence.

If a placeholder cannot be resolved, the ExternalModel status is set to `Failed` with a
message listing the missing config keys.

### `weight`

Used for weighted random traffic splitting when multiple provider refs are defined.
See [Multi-provider traffic splitting](multi-provider.md) for details.

### Status

```bash
kubectl get externalmodel claude -n llm -o jsonpath='{.status}'
# {"phase":"Ready","httpRouteName":"claude","conditions":[...]}
```

The `httpRouteName` field identifies the HTTPRoute created by the controller, which
downstream policy controllers (e.g., maas-controller) can use to attach auth/rate-limit
policies without assuming naming conventions.

## How the gateway processes a request

1. Client sends a chat completions request with `"model": "claude-sonnet"` — either via the path-routed URL (`/{namespace}/{modelName}/v1/chat/completions`) or body-routed (`/v1/chat/completions` with model in the request body, which is the default for ExternalModel routing)
2. `body-field-to-header` extracts model name → `X-Gateway-Model-Name: claude-sonnet`
3. `model-provider-resolver` looks up `claude-sonnet` → resolves ExternalProvider, selects
   a provider ref (weighted random if multiple), writes provider info to CycleState
4. `api-translation` reads `(inputFormat, outputFormat)` from CycleState, translates the
   request body and path
5. `apikey-injection` swaps the client's MaaS API key for the provider credential
6. Gateway forwards to the provider's endpoint
7. Response is translated back and returned to the client

## Complete example

### Direct Anthropic

```yaml
---
apiVersion: v1
kind: Secret
metadata:
  name: anthropic-key
  namespace: llm
  labels:
    inference.llm-d.ai/ipp-managed: "true"
type: Opaque
stringData:
  api-key: sk-ant-...
---
apiVersion: inference.opendatahub.io/v1alpha1
kind: ExternalProvider
metadata:
  name: anthropic-prod
  namespace: llm
spec:
  provider: anthropic
  endpoint: api.anthropic.com
  auth:
    type: apikey
    secretRef:
      name: anthropic-key
---
apiVersion: inference.opendatahub.io/v1alpha1
kind: ExternalModel
metadata:
  name: claude
  namespace: llm
spec:
  modelName: claude-sonnet
  externalProviderRefs:
    - ref:
        name: anthropic-prod
      targetModel: claude-sonnet-4-20250514
      apiFormat: messages
      path: /v1/messages
```

### Vertex AI (Gemini, OpenAI-compatible)

```yaml
---
apiVersion: v1
kind: Secret
metadata:
  name: gcp-sa
  namespace: llm
  labels:
    inference.llm-d.ai/ipp-managed: "true"
type: Opaque
stringData:
  gcp-service-account-json: |
    {"type":"service_account","project_id":"my-project",...}
---
apiVersion: inference.opendatahub.io/v1alpha1
kind: ExternalProvider
metadata:
  name: vertex-gcp
  namespace: llm
spec:
  provider: vertex-openai
  endpoint: us-central1-aiplatform.googleapis.com
  auth:
    type: oauth2
    secretRef:
      name: gcp-sa
  config:
    project: my-gcp-project
    location: us-central1
    endpoint: openapi
---
apiVersion: inference.opendatahub.io/v1alpha1
kind: ExternalModel
metadata:
  name: gemini
  namespace: llm
spec:
  externalProviderRefs:
    - ref:
        name: vertex-gcp
      targetModel: gemini-2.0-flash
      apiFormat: openai-chat
      path: /v1/projects/{project}/locations/{location}/endpoints/{endpoint}/chat/completions
```

## Troubleshooting

| Symptom | Cause | Fix |
|---------|-------|-----|
| `ExternalModel status: Failed — ExternalProvider not found` | Provider CR missing or wrong namespace | Create ExternalProvider in same namespace |
| `ExternalModel status: Failed — ExternalProvider not ready` | Provider controller not running or provider CRD not installed | Check BBR pod logs; ensure CRDs installed |
| `authType credentials not found` | Secret missing `ipp-managed` label | `kubectl label secret <name> inference.llm-d.ai/ipp-managed=true` |
| `path has unresolved placeholders [location]` | Config key missing from provider and model | Add `location: <value>` to ExternalProvider config |
| `unsupported format combination: openai-chat → azure-openai` | Wrong `apiFormat` value | Use `openai-chat` for Azure OpenAI, not `azure-openai` |
| `invalid inference.opendatahub.io/port annotation` | Port annotation not a valid integer 1–65535 | Fix the annotation value |
| `invalid inference.opendatahub.io/tls annotation` | TLS annotation not exactly `"true"` or `"false"` | Use lowercase `"true"` or `"false"` (not `"True"`, `"1"`, etc.) |
| `insecure transport configuration: plaintext transport (TLS disabled) is not allowed with auth type "apikey"` | TLS disabled with `apikey` or `sigv4` auth | Enable TLS (`"true"`) or switch to `oauth2` auth — plaintext transport exposes credentials (CWE-319) |
