# WorkerResourceTemplate

`WorkerResourceTemplate` lets you attach arbitrary Kubernetes resources — HPAs, PodDisruptionBudgets, custom CRDs — to each worker version that has running workers. The controller creates one copy of the resource per worker version with a running Deployment, automatically wired to the correct versioned Deployment.

## Why you need this

The Temporal Worker Controller creates one Kubernetes `Deployment` per worker version (Build ID). If you attach an HPA directly to a single Deployment, it breaks as versions roll over — the old HPA still targets the old Deployment, the new Deployment has no HPA, and you have to manage cleanup yourself.

`WorkerResourceTemplate` solves this by treating the resource as a template. The controller renders one instance per worker version with running workers, injects the correct versioned Kubernetes Deployment name, injects per-version metrics tags where appropriate, and cleans up automatically when the versioned Deployment is deleted (e.g., during the sunset process after traffic has drained).

This is also the recommended mechanism for metric-based or backlog-based autoscaling: attach a standard HPA with custom metrics to your workers and the controller keeps one per running worker version, each pointing at the right Deployment and version-tagged metrics.

## How it works

1. You create a `WorkerResourceTemplate` that references a `WorkerDeployment` and contains the resource spec in `spec.template`.
2. The validating webhook checks that you have permission to manage that resource type yourself (SubjectAccessReview), and that the resource kind is on the allowed list (see below). The controller also replays the allowed-kinds check on each reconcile, so an out-of-list kind is rejected before anything is applied even in deployments that do not run the webhook.
3. On each reconcile loop, the controller renders one copy of `spec.template` per worker version with a running Deployment, injects fields (see below), and applies it via Server-Side Apply. If you set `spec.versionStatuses`, only versions with a listed status get a copy (see [Selecting versions by status](#selecting-versions-by-status)).
4. Each per-version copy is deleted by the controller when its corresponding Kubernetes Deployment is deleted per the sunset policy, or when its version changes to a status that `spec.versionStatuses` does not list.
5. `WorkerResourceTemplate.status.versions` is updated with the applied/failed status for each version.

## Auto-injection

The controller auto-injects the fields below when you set them to `{}` (empty object) in `spec.template`. `{}` is the explicit opt-in sentinel:
- If you omit the field entirely, nothing is injected.
- If you set a non-empty value, the webhook rejects the `WorkerResourceTemplate` because the controller owns these fields.

| Field | Scope | Injected value                                                                                                              |
|-------|-------|-----------------------------------------------------------------------------------------------------------------------------|
| `scaleTargetRef` | Anywhere in `spec` (recursive) | `{apiVersion: apps/v1, kind: Deployment, name: <versioned-deployment-name>}`                                                |
| `spec.targetRef` | Only at this exact path | `{apiVersion: apps/v1, kind: Deployment, name: <versioned-deployment-name>}`                                                |
| `spec.selector.matchLabels` | Only at this exact path | `{temporal.io/build-id: <buildID>, temporal.io/deployment-name: <wdName>}`, plus `temporal.io/worker-group: <group>` for versions with worker groups |
| `spec.metrics[*].external.metric.selector.matchLabels` | Each External metric entry where `matchLabels` is present | `{temporal_worker_deployment_name: <ns>_<wd-name>, temporal_worker_build_id: <buildID>, temporal_namespace: <temporal-ns>}` |
| `spec.metrics[*].external.metricSelector.matchLabels` (WPA) | Each External metric entry where `matchLabels` is present | `{temporal_worker_deployment_name: <ns>_<wd-name>, temporal_worker_build_id: <buildID>, temporal_namespace: <temporal-ns>}` |

`scaleTargetRef` injection is recursive and covers HPAs, WPAs, and other autoscaler CRDs.

`spec.targetRef` covers VerticalPodAutoscalers and Datadog's DatadogPodAutoscaler, which name their target in `spec.targetRef` instead of `scaleTargetRef`.

`spec.selector.matchLabels` uses `{}` as the opt-in sentinel — absent means no injection; `{}` means inject pod selector labels.

`spec.metrics[*].external.metric.selector.matchLabels` appends the three Temporal metric identity labels (`temporal_worker_deployment_name`, `temporal_worker_build_id`, `temporal_namespace`) to any External metric selector where the `matchLabels` key is present (including `{}`). User labels like `task_type: "Activity"` coexist — the controller merges its keys alongside whatever you provide. If `matchLabels` is absent on a metric entry, no injection occurs for that entry.

The Watermark Pod Autoscaler (`datadoghq.com/v1alpha1`) uses the same External metric shape with one field-name difference: its label selector lives at `spec.metrics[*].external.metricSelector` instead of `external.metric.selector`. The same three labels are injected there with the same opt-in semantics.

For self-hosted Temporal Server metrics, set the Helm value `workerResourceTemplate.hpaMatchLabelsStripTemporalPrefix: true` (or run the controller with `--wrt-hpa-match-labels-strip-temporal-prefix`). The controller injects `worker_deployment_name`, `worker_build_id`, and `namespace`, and rewrites the values the way the server's default Prometheus reporter does: every character outside `[A-Za-z0-9_]` becomes `_`. An auto-generated Build ID `service-e86a427173154a90-db48` is selected as `service_e86a427173154a90_db48`, and a deployment `default/my-worker` is selected as `default_my_worker`. Leave the flag off for Temporal Cloud OpenMetrics, which keeps hyphens.

KEDA's `temporal` trigger is not rewritten. `workerDeploymentName`, `workerDeploymentBuildId`, and `namespace` stay the identifiers the Temporal API expects.

The webhook rejects any template that hardcodes `temporal_worker_deployment_name`, `temporal_worker_build_id`, or `temporal_namespace` in a metric selector — these are always controller-owned. When prefix stripping is enabled, it also rejects `worker_deployment_name`, `worker_build_id`, and `namespace`.

## Template variables

Any string in `spec.template` may contain these tokens. The controller replaces them on each rendered copy:

| Token | Value |
|-------|-------|
| `{{temporal_worker_deployment_name}}` | `<ns>_<wd-name>` |
| `{{temporal_worker_build_id}}` | `<buildID>` |
| `{{temporal_namespace}}` | `<temporal-ns>` |

The values are the same ones appended to `spec.metrics[*].external.metric.selector.matchLabels`. The controller replaces the exact token, the same way an empty `matchLabels: {}` or `""` opts in to injection.

When `workerResourceTemplate.hpaMatchLabelsStripTemporalPrefix` is enabled, the tokens are `{{worker_deployment_name}}`, `{{worker_build_id}}`, and `{{namespace}}`, and their values use that same Prometheus form (`-`, `.`, and `/` become `_`).

Use the tokens in KEDA triggers whose query is a single string (`prometheus`, `datadog`, `dynatrace`, and others) so each ScaledObject filters metrics to one worker version. See [examples/wrt-keda-prometheus.yaml](../examples/wrt-keda-prometheus.yaml).

## Worker groups

For a `WorkerDeployment` with [Worker Groups](worker-groups.md), a `WorkerResourceTemplate` renders a copy for each group's Deployment in every version. Each copy points at its own group's Deployment and selects only that group's pods. Set `spec.workerGroups` to limit the template to the listed groups:

```yaml
spec:
  workerDeploymentRef:
    name: documents
  workerGroups: [parse, extract]
```

Leave `spec.workerGroups` unset to cover every group. This also covers a `WorkerDeployment` without groups, so a template keeps working when its `WorkerDeployment` moves to groups. `default` can't be listed.

Removing a group from the list deletes that group's copies. Each copy has its own entry in `status.versions`, with `workerGroup` set. If a listed group isn't declared by the `WorkerDeployment` and no version has it, the `Ready` condition is `False` with reason `WorkerGroupNotFound`, and the message names the group. The webhook warns about it too.

Backlog metrics are tagged with the deployment name and Build ID, not the group. Add `task_queue` to `matchLabels` so each group scales on its own queue.

## Selecting versions by status

By default, a `WorkerResourceTemplate` renders a copy for every version with a running Deployment, whatever its status. A Current version and a version that drains for days behind pinned workflows then get the same policy.

Set `spec.versionStatuses` to render copies only for versions with one of the listed [version statuses](concepts.md#version-states): `Inactive`, `Ramping`, `Current`, `Draining`, or `Drained`. If you leave it unset, every status is selected.

You cannot list `NotRegistered` or `Created`:

- Before the workers of the first version register, Temporal has no worker deployment, so the controller cannot tell a `NotRegistered` version from missing Temporal state. Such a template would get a copy on later rollouts, but not for the first version. To get a copy before the promotion, list `Inactive`.
- Temporal reports `Created` only for a version that was made with the `CreateWorkerDeploymentVersion` API before any worker polled. The controller does not make versions that way.

Two templates for the same `WorkerDeployment` get different resource names, so you can split the statuses between them.

For example, two HPAs: one that scales versions that receive new workflows on backlog, and one that keeps past versions small while they finish their pinned workflows:

```yaml
apiVersion: temporal.io/v1alpha1
kind: WorkerResourceTemplate
metadata:
  name: my-worker-hpa-current
  namespace: my-namespace
spec:
  workerDeploymentRef:
    name: my-worker
  versionStatuses: [Inactive, Ramping, Current]
  template:
    apiVersion: autoscaling/v2
    kind: HorizontalPodAutoscaler
    spec:
      scaleTargetRef: {}
      minReplicas: 3
      maxReplicas: 50
      metrics:
        - type: External
          external:
            metric:
              name: temporal_approximate_backlog_count
              selector:
                matchLabels: {}
            target:
              type: AverageValue
              averageValue: "10"
---
apiVersion: temporal.io/v1alpha1
kind: WorkerResourceTemplate
metadata:
  name: my-worker-hpa-past
  namespace: my-namespace
spec:
  workerDeploymentRef:
    name: my-worker
  versionStatuses: [Draining, Drained]
  template:
    apiVersion: autoscaling/v2
    kind: HorizontalPodAutoscaler
    spec:
      scaleTargetRef: {}
      minReplicas: 1
      maxReplicas: 2
      metrics:
        - type: External
          external:
            metric:
              name: temporal_approximate_backlog_count
              selector:
                matchLabels: {}
            target:
              type: AverageValue
              averageValue: "10"
```

### How copies follow status changes

The controller reads the version statuses from Temporal on each reconcile, about every 10 seconds.

- When a version changes to a status that is not listed, the controller deletes its copy. When the version changes back, for example after a rollback, the controller renders the copy again.
- A new version gets no copy until it reaches a listed status. During a rollout, the new version is `NotRegistered` until its workers register, and then `Inactive` before it becomes `Ramping` or `Current`.
- A copy follows a status change in the next reconcile, not at the same moment. After a promotion, it can take up to about 10 seconds before the new Current version gets its copy and the previous Current version loses its copy.
- In each reconcile, the controller deletes copies before it applies new ones. When a version moves from one template to the other, it loses the old copy before it gets the new one, so both copies do not exist at the same time. If a delete fails, both copies exist until the controller retries the delete and it succeeds.
- If Temporal returns no worker deployment state, the controller cannot tell the version statuses. Templates with `spec.versionStatuses` then keep their existing copies, and create no new ones, until the statuses are known again. They also keep their conditions and `status.observedGeneration`, so a spec change shows as in progress until then.
- A template that matches no live version has an empty `status.versions` and reports `Ready=True`.

### Splitting autoscalers by status

When an autoscaler such as an HPA or a KEDA ScaledObject manages replicas (`spec.deployment.replicas` is unset), follow these rules:

- **List `Inactive` in the template for new versions.** A new versioned Deployment starts at 1 replica. If its autoscaler copy only appears when the version is `Ramping` or `Current`, the version takes new workflows at 1 replica until the copy is applied and the autoscaler reacts. With `Inactive` listed, the copy exists before the promotion.
- **Cover `Draining` and `Drained` in another autoscaler template.** When an autoscaler manages replicas, the controller ignores `spec.drainingDeployment.replicas`. If a draining version is at 0 replicas, the controller scales it back up to 1 so it can finish draining, unless the template covering draining versions is configured to scale from zero (such as KEDA with `minReplicaCount: 0`). A version that loses its autoscaler keeps its last replica count until the sunset scale-down.
- **Do not let two autoscaler templates select the same status.** Two autoscalers that target the same Deployment fight over its replica count.

The controller removes the autoscaler copy of a version that it holds at zero replicas, even when a template lists the status of that version. Otherwise the autoscaler would scale the version up again. This applies to a Drained version after `sunset.scaledownDelay`, and to an Inactive version that is no longer the rollout target, for example because a newer build replaced it before its promotion. A template counts as an autoscaler when it has a `scaleTargetRef`, or when it is a DatadogPodAutoscaler with `spec.targetRef`. A VerticalPodAutoscaler does not change the replica count, so it is kept until the versioned Deployment is deleted.

## Resource naming

Each per-Build-ID copy is given a unique, DNS-safe name derived from the `(wdName, wrtName, buildID)` triple. Names are capped at 47 characters to be safe for all Kubernetes resource types, including Deployment (which has pod-naming constraints that effectively limit Deployment names to ~47 characters). The name always ends with an 8-character hash of the full triple, so uniqueness is guaranteed even when the human-readable prefix is truncated.

Use `kubectl get <kind>` after a reconcile to see the created resources and their names.

## Allowed resource kinds and RBAC

`workerResourceTemplate.allowedResources` in Helm values serves two purposes at once: it defines which resource kinds the webhook will accept, and it drives the RBAC rules granted to the controller's `ClusterRole`. Only kinds listed here can be embedded in a `WorkerResourceTemplate`. The controller also enforces the same list at reconcile time, both when it applies and when it deletes rendered copies, so the restriction holds even in deployments without the webhook. Before it deletes a copy, it also checks that the WorkerResourceTemplate controls the resource, so it never deletes a same-named resource it did not create.

The default allows HPAs:

```yaml
workerResourceTemplate:
  allowedResources:
    - kinds: ["HorizontalPodAutoscaler"]
      apiGroups: ["autoscaling"]
      resources: ["horizontalpodautoscalers"]
```

To also allow PodDisruptionBudgets, add an entry:

```yaml
workerResourceTemplate:
  allowedResources:
    - kinds: ["HorizontalPodAutoscaler"]
      apiGroups: ["autoscaling"]
      resources: ["horizontalpodautoscalers"]
    - kinds: ["PodDisruptionBudget"]
      apiGroups: ["policy"]
      resources: ["poddisruptionbudgets"]
```

Each entry has three fields:
- `kinds` — kind names the webhook accepts (case-insensitive); the controller enforces the same list at reconcile time, before any resource is applied
- `apiGroups` — API groups used to generate the controller's RBAC rules
- `resources` — resource names used to generate the controller's RBAC rules

### What the webhook checks

When you create or update a `WorkerResourceTemplate`, the webhook performs SubjectAccessReviews to verify:

1. **You** (the requesting user) can create/update the embedded resource type in that namespace.
2. **The controller's service account** can create/update the embedded resource type in that namespace.

If either check fails, the request is rejected. This prevents privilege escalation — you cannot use `WorkerResourceTemplate` to create resources you don't already have permission to create yourself.

The webhook makes the same checks with the `delete` verb when you delete a `WorkerResourceTemplate`, because deleting it removes every resource rendered from it. For that check to cover those resources, the embedded resource's group and kind cannot change after creation. Changing the API version within the same group, such as `autoscaling/v1` to `autoscaling/v2`, is allowed. To switch to a different resource type, create a new `WorkerResourceTemplate`.

Users who create `WorkerResourceTemplates` need RBAC permission to manage the embedded resource type directly. For example, to let a team create `WorkerResourceTemplates` that embed HPAs, they need the standard `autoscaling` permissions in their namespace.

## Webhook TLS

The `WorkerResourceTemplate` validating webhook requires TLS. The Helm chart uses cert-manager to provision the certificate (`certmanager.enabled: true` is the default).

If cert-manager is not already installed in your cluster, install it separately before installing the controller chart ([cert-manager installation docs](https://cert-manager.io/docs/installation/)).
## Example: HPA per worker version

```yaml
apiVersion: temporal.io/v1alpha1
kind: WorkerResourceTemplate
metadata:
  name: my-worker-hpa
  namespace: my-namespace
spec:
  # Reference the WorkerDeployment to attach to.
  workerDeploymentRef:
    name: my-worker

  # The resource template. The controller creates one copy per worker version
  # with a running Deployment.
  template:
    apiVersion: autoscaling/v2
    kind: HorizontalPodAutoscaler
    spec:
      # {} tells the controller to auto-inject the versioned Deployment reference.
      # Do not set this to a real value — the webhook will reject it.
      scaleTargetRef: {}
      minReplicas: 2
      maxReplicas: 10
      metrics:
        - type: Resource
          resource:
            name: cpu
            target:
              type: Utilization
              averageUtilization: 70
        # For backlog-based scaling, add an External metric entry.
        # temporal_worker_deployment_name, build_id, and temporal_namespace are injected
        # automatically — do not set them here.
        - type: External
          external:
            metric:
              name: temporal_approximate_backlog_count
              selector:
                matchLabels:
                  task_type: "Activity"
            target:
              type: AverageValue
              averageValue: "10"
```

See [examples/wrt-hpa.yaml](../examples/wrt-hpa.yaml) for an example pre-configured for the helloworld demo.

## Example: PodDisruptionBudget per worker version

```yaml
apiVersion: temporal.io/v1alpha1
kind: WorkerResourceTemplate
metadata:
  name: my-worker-pdb
  namespace: my-namespace
spec:
  workerDeploymentRef:
    name: my-worker
  template:
    apiVersion: policy/v1
    kind: PodDisruptionBudget
    spec:
      minAvailable: 1
      # {} tells the controller to auto-inject {temporal.io/build-id, temporal.io/deployment-name}.
      selector:
        matchLabels: {}
```

## Example: VerticalPodAutoscaler per worker version

> **Note:** VerticalPodAutoscaler must be installed in the cluster separately before you add it to `allowedResources`. The Temporal Worker Controller does not install it. See the [VPA installation guide](https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/installation.md).

VerticalPodAutoscaler is not in the default allowed list. Add it to `workerResourceTemplate.allowedResources` first:

```yaml
workerResourceTemplate:
  allowedResources:
    - kinds: ["HorizontalPodAutoscaler"]
      apiGroups: ["autoscaling"]
      resources: ["horizontalpodautoscalers"]
    - kinds: ["VerticalPodAutoscaler"]
      apiGroups: ["autoscaling.k8s.io"]
      resources: ["verticalpodautoscalers"]
```

```yaml
apiVersion: temporal.io/v1alpha1
kind: WorkerResourceTemplate
metadata:
  name: my-worker-vpa
  namespace: my-namespace
spec:
  workerDeploymentRef:
    name: my-worker
  template:
    apiVersion: autoscaling.k8s.io/v1
    kind: VerticalPodAutoscaler
    spec:
      # {} tells the controller to auto-inject the versioned Deployment reference.
      targetRef: {}
      updatePolicy:
        # Initial sets requests only when a pod is created, so VPA never evicts a running worker.
        updateMode: "Initial"
```

See [Vertical scaling with VPA](scaling-recommendations.md#vertical-scaling-with-vpa) for the other update modes and which HPA and KEDA combinations are safe.

## Example: DatadogPodAutoscaler per worker version

> **Note:** The [Datadog Pod Autoscaler](https://docs.datadoghq.com/containers/autoscaling/) (`datadoghq.com/v1alpha2`) is installed and run by the Datadog Cluster Agent. The Temporal Worker Controller does not install it.

DatadogPodAutoscaler is not in the default allowed list. Add it to `workerResourceTemplate.allowedResources` first:

```yaml
workerResourceTemplate:
  allowedResources:
    - kinds: ["HorizontalPodAutoscaler"]
      apiGroups: ["autoscaling"]
      resources: ["horizontalpodautoscalers"]
    - kinds: ["DatadogPodAutoscaler"]
      apiGroups: ["datadoghq.com"]
      resources: ["datadogpodautoscalers"]
```

A DatadogPodAutoscaler names its target in `spec.targetRef`, so set it to `{}` for the controller to inject the versioned Deployment. Its metric objectives are Datadog query strings rather than label selectors, so scope them to one version with the [template variables](#template-variables):

```yaml
apiVersion: temporal.io/v1alpha1
kind: WorkerResourceTemplate
metadata:
  name: my-worker-dpa
  namespace: my-namespace
spec:
  workerDeploymentRef:
    name: my-worker
  template:
    apiVersion: datadoghq.com/v1alpha2
    kind: DatadogPodAutoscaler
    spec:
      # {} tells the controller to auto-inject the versioned Deployment reference.
      targetRef: {}
      owner: Local
      constraints:
        minReplicas: 1
        maxReplicas: 10
      objectives:
        - type: CustomQuery
          customQuery:
            request:
              queries:
                - name: backlog
                  source: Metrics
                  metrics:
                    # The tokens are replaced with this version's values in each rendered copy.
                    query: "avg:temporal_cloud_v1_approximate_backlog_count{temporal_worker_deployment_name:{{temporal_worker_deployment_name}},temporal_worker_build_id:{{temporal_worker_build_id}}}"
            value:
              type: AbsoluteValue
              absoluteValue: "10"
            window: 5m
```

Use the metric name and tags that your Datadog account receives. Like an HPA, a DatadogPodAutoscaler drives the replica count, so the controller removes its copy of a version that it holds at zero replicas. See [examples/wrt-dpa.yaml](../examples/wrt-dpa.yaml) for a resource-based objective.

## Checking status

```bash
# See all WorkerResourceTemplates and which WorkerDeployment they reference
kubectl get WorkerResourceTemplate -n my-namespace

# See per-Build-ID apply status
kubectl get WorkerResourceTemplate my-worker-hpa -n my-namespace \
  -o jsonpath='{.status.versions}' | jq .

# See the created HPAs
kubectl get hpa -n my-namespace
```
