# Scaling Recommendations

This document describes practical reactivity and reliability tradeoffs when scaling Temporal workers per worker deployment version on Kubernetes, and recommends which tool fits which workload pattern.

The `internal/demo/` example wires the HPA path described here. The KEDA path is a supported alternative that polls the Temporal API directly instead of going through a metrics pipeline. They can't both run in the same cluster, because Kubernetes allows only one provider for the `external.metrics.k8s.io` API and each of them claims it.

To size each pod's CPU and memory rather than the number of pods, see [Vertical scaling with VPA](#vertical-scaling-with-vpa).

Without an autoscaler, when the controller manages replicas, you can run Draining versions at fewer replicas than the Current version with `spec.drainingDeployment.replicas`. See [Draining version Deployment configuration](configuration.md#draining-version-deployment-configuration). With an autoscaler, give Draining versions their own autoscaler with `spec.versionStatuses`. See [Splitting autoscalers by status](worker-resource-templates.md#splitting-autoscalers-by-status).

## TL;DR

We recommend choosing a scaler approach that aligns with the workload pattern your application exhibits.

| Workload pattern | Recommendation |
|------------------|----------------|
| Continuous traffic (task queue always loaded) | HPA + prometheus-adapter* |
| Idle periods >5 min between work AND needs scale-from-zero | KEDA Temporal scaler |
| Required reactivity < ~60 s from first backlog | KEDA Temporal scaler |
| Required reactivity ~90 s typical, tolerant of occasional multi-minute stalls | HPA + prometheus-adapter |
| 1000s of task queues and worker deployment versions  | HPA + prometheus-adapter |

\* We tested and are discussing prometheus in detail, but there are other
ways to pipe Cloud Metrics -> HPA that have similar caveats with slightly
different timing depending on configuration

We discuss the Prometheus Metrics Adapter in depth because it is free to
install so we have tested it with the Worker Controller end to end, but the
Temporal Cloud Metrics -> HPA method is expected to work with other metrics
providers as long as the metrics provider can ingest Temporal Cloud Metrics
from our OpenMetrics endpoint, and the metrics provider has a Kubernetes
adapter to pipe those metrics to HPA and uses the native HPA `matchLabels`
format to create a per-version metrics query. Using a different aggregation
layer could incur additional delays, depending on the configuration of that
layer.

Examples of potential combinations:

- **Prometheus** (detailed in this document)
 * Temporal Cloud Metrics integration (Temporal Cloud -> Prometheus)
 * HPA adapter (Prometheus -> HPA)
- **Datadog**
 * Temporal Cloud Metrics integration (Temporal Cloud -> DataDog)
 * HPA adapter (DataDog -> HPA)
- **New Relic**
 * Temporal Cloud Metrics integration (Temporal Cloud -> New Relic)
 * HPA adapter (New Relic -> HPA)
- **OpenTelemetry Collector**
 * Temporal Cloud Metrics integration (Temporal Cloud -> OpenTelemetry)
 * AWS CloudWatch OpenTelemetry integration (OpenTelemetry -> CloudWatch)
 * HPA adapter for AWS CloudWatch (CloudWatch -> HPA)

KEDA can scope the `temporal` trigger to one version with controller-owned metadata, and other triggers (`prometheus`, `datadog`, `dynatrace`) by substituting [per-version query tokens](#per-version-query-tokens) in the query string.

## HPA scaling signal

This section describes the signal used by HPA + prometheus adapter to adjust the count of workers in a Kubernetes deployment managed by Temporal Worker Controller.

There are two metric data points that are scraped by HPA + prometheus adapter.

`temporal_cloud_v1_approximate_backlog_count` (or just "backlog") is a measurement of the number of pending tasks on a particular task queue that are waiting for a poller (a worker) to pull that task and process it. This is a metric provided by [Temporal Cloud's OpenMetrics aggregation service][tc-openmetrics].

`temporal_slot_utilization` (or just "slot util") is emitted directly by Workers (no Temporal Cloud aggregation), scraped at the Prometheus `ServiceMonitor` interval (~10–30 s), and reflects the current state of a particular Worker. This metric rises *before* backlog accumulates. In other words, slots on the Worker saturate first, then queueing starts.

For a continuously-loaded task queue, important events from "backlog appears" to "HPA scales up" can be visualized like so:

```
backlog appears at T0
  └─ Temporal Cloud OpenMetrics emission cadence     + ~60s worst-case  (~1 sample/minute)
       └─ Prometheus scrape interval                 + ~10s
            └─ HPA poll interval                     + ~15s
                 └─ scale-up stabilization window    + taken from HPA configuration
                      └─ first replica added
```

Per-Worker tunable configuration options is outside the scope of this document.

Please refer to the [documentation][worker-perf] for recommendations on when to use different [slot allocation strategies][slot-alloc-strat] for different workloads.

Briefly, however, follow this advice:

> Scenarios with tasks that have variable, or very high, per-task resource
> needs should rely on fixed-size suppliers and manual tuning rather than
> resource-based suppliers.

[tc-openmetrics]: https://docs.temporal.io/cloud/metrics/openmetrics
[worker-perf]: https://docs.temporal.io/develop/worker-performance
[slot-alloc-strat]: https://docs.temporal.io/develop/worker-performance/runtime-tuning#choosing-slot-supplier-types

## HPA strengths

Because HPA uses a single OpenMetrics scrape to gather all series for the namespace in a single HTTP request, the HPA approach scales independently of namespace count. The single HTTP request for OpenMetrics more efficient than KEDA's Temporal API-based approach, and will not run into Temporal API rate limiting problems (see section below on [KEDA limitations](#keda-limitations)).

HPA + prometheus adapter can be configured to look at both slot utilization and backlog provides fast scale-up via slot util and a backlog-driven backstop to prevent overly reactive replica count adjustment. Slot utilization can be used to prevent overly reactive scale-down when backlog is zero but the workers are well-utilized and replica count is right-sized for the workload.

## HPA limitations

This section describes two known limitations for HPA + prometheus adapter.

Temporal Cloud's OpenMetrics endpoint may sometimes return the same embedded timestamps on repeated scrapes for each series across the account simultaneously — backlog series, action counts, error counts, every queue, every namespace. This delay in returning fresh metrics data can impact the speed to which HPA + prometheus adapter scales out or in the replica count for a worker deployment version. This means that HPA + prometheus adapter may not be a good solution if your workload cannot tolerate occasional multi-minute scaling pauses.

> **Warning**: There is an [up to 3 minute potential delay][om-delay] before exported metrics are available in the Temporal Cloud OpenMetrics endpoint for new task queues.

> **Note**: This is why `metricsRelistInterval: 5m` is the recommended setting: the discovery window must comfortably exceed the longest expected delay so the metric does not deregister, otherwise re-registration waits up to one more relist cycle after delivery resumes.

HPA cannot scale your Worker Deployment from zero because the signal for scaling does not yet exist. The signal for scaling is the backlog metric for the task queue associated with the workers in the Worker Deployment. This metric will not exist until there is at least one worker polling the task queue.

In addition to the "first worker start" problem, for customers using Temporal Cloud, if there are no polling workers for a task queue for more than 5 minutes, Temporal Cloud will unload the task queue from memory. Unloaded task queues do not emit metrics, and therefore the signal that HPA uses to scale up will not be present.

Submitting a workflow does load the task queue back into memory, but the metric still won't reach the HPA until the next OpenMetrics emission cycle (~1 minute). By the time the HPA reacts, you've already had ~1+ minute of unprovisioned work.

[om-delay]: https://docs.temporal.io/cloud/metrics/openmetrics#overview

## HPA example configuration

Here is an example HPA + prometheus adapter configuration (snipped for brevity).

**Scrape config** (`internal/demo/k8s/prometheus-stack-values.yaml`):
```yaml
- job_name: temporal_cloud
  scrape_interval: 10s
  honor_timestamps: true
  metrics_path: /v1/metrics
  params:
    labels:
      - temporal_worker_deployment_name
      - temporal_worker_build_id
```

**prometheus-adapter rule** (`internal/demo/k8s/prometheus-adapter-values.yaml`):
```yaml
metricsRelistInterval: 5m   # must accommodate Cloud's ~3-min embedded-timestamp lag
rules:
  external:
    - seriesQuery: 'temporal_cloud_v1_approximate_backlog_count{temporal_worker_build_id!="__unversioned__"}'
      metricsQuery: 'sum(<<.Series>>{<<.LabelMatchers>>})'
      name:
        as: "temporal_cloud_v1_approximate_backlog_count"
      resources:
        namespaced: false
```

The `seriesQuery` filter excludes `__unversioned__` series. Without it, accounts with many unversioned namespaces produce 5000+ series in the discovery response, which slows or breaks adapter discovery. The filter scopes discovery to versioned workloads.

**HPA template** (`examples/wrt-hpa-backlog.yaml`): two metrics — slot utilization (fast leading signal, scale-up gate) and backlog count (confirming signal, AverageValue target).

```yaml
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
spec:
  scaleTargetRef: {}
  minReplicas: 1
  maxReplicas: 30
  metrics:
    - type: External
      external:
        metric:
          name: temporal_slot_utilization
          selector:
            matchLabels:
              worker_type: "ActivityWorker"
        target:
          type: AverageValue
          value: "0.75"

    - type: External
      external:
        metric:
          name: temporal_cloud_v1_approximate_backlog_count
          selector:
            matchLabels:
              temporal_task_queue: "default_helloworld"
              task_type: "Activity"
        target:
          type: AverageValue
          averageValue: "1"
  behavior:
    scaleUp:
      stabilizationWindowSeconds: 30
      policies:
        - type: Percent
          value: 10
          periodSeconds: 10
      selectPolicy: Max

    scaleDown:
      stabilizationWindowSeconds: 120
      policies:
      - type: Percent
        value: 10
        periodSeconds: 10
      selectPolicy: Max
```

## KEDA scaling signal

This section describes the signal used by KEDA's Temporal scaler to adjust the count of workers in a Kubernetes deployment managed by Temporal Worker Controller.

KEDA calls `DescribeWorkerDeploymentVersion` over gRPC directly against the Temporal server, reading the approximate backlog count for one specific Worker Deployment Version, with nothing scraped, aggregated, or relabelled along the way.

As of September, 2026, and the v2.20.0 KEDA Temporal Scaler release, backlog is the only signal on the `temporal` trigger, which has consequences for scale-down; see [KEDA limitations](#keda-limitations). Other triggers select a per-version series with [query tokens](#per-version-query-tokens).

Three fields do most of the tuning:

| Field | Default | Effect |
|-------|---------|--------|
| `pollingInterval` | 30s | how often KEDA queries Temporal. See [KEDA limitations](#keda-limitations) for the polling budget |
| `targetQueueSize` | 5 | target backlog per replica; the HPA adds replicas when the backlog per active replica exceeds it |
| `cooldownPeriod` | 300s | applies only when scaling to zero and has no effect when `minReplicaCount` is 1 or higher |

For HPA users, the equivalent of `scaleDown.stabilizationWindowSeconds` is available at `advanced.horizontalPodAutoscalerConfig.behavior.scaleDown.stabilizationWindowSeconds`. KEDA creates an HPA behind each ScaledObject, and any `behavior` settings you provide are copied to it unchanged.

## KEDA strengths

Because there is no metrics aggregation pipeline in front of the KEDA Temporal Scaler, there is no delay in receiving the scaling signal. With HPA, there is a delay introduced by Temporal Cloud's metrics aggregation service. See [HPA scaling signal](#hpa-scaling-signal) for more information.

Per-version scoping of the `temporal` trigger needs no Temporal Cloud configuration. HPA, and KEDA triggers that query a metrics backend, need the `temporal_worker_deployment_name` and `temporal_worker_build_id` labels on the series. With prefix stripping enabled, those series use `worker_deployment_name` and `worker_build_id`, and the values are sanitized to match a self-hosted server's default Prometheus reporter (`-`, `.`, and `/` become `_`).

## Per-version query tokens

Prometheus, Datadog, and Dynatrace triggers take a query string. Any string in the WorkerResourceTemplate may include:

| Token | Value |
|-------|-------|
| `{{temporal_worker_deployment_name}}` | `<ns>_<wd-name>` |
| `{{temporal_worker_build_id}}` | `<buildID>` |
| `{{temporal_namespace}}` | `<temporal-ns>` |

Those are the same values appended to HPA external metric `matchLabels`. The controller replaces the exact token, the same way an empty `matchLabels: {}` or `""` opts in to injection. When `workerResourceTemplate.hpaMatchLabelsStripTemporalPrefix` is enabled, the tokens are `{{worker_deployment_name}}`, `{{worker_build_id}}`, and `{{namespace}}`, with `-`, `.`, and `/` replaced by `_` so they match self-hosted Prometheus. See [examples/wrt-keda-prometheus.yaml](../examples/wrt-keda-prometheus.yaml).

## KEDA limitations

Per-version scaling with the `temporal` trigger requires KEDA >= 2.20.0, which added the `workerDeploymentName` and `workerDeploymentBuildId` trigger metadata ([kedacore/keda#7672](https://github.com/kedacore/keda/pull/7672)), and Temporal Worker Controller >= v1.8.0, which auto-injects them. Earlier KEDA releases can only query a task queue in aggregate across all versions.

The `temporal` trigger is scoped to one version through `workerDeploymentName`, `workerDeploymentBuildId`, and `namespace`. It reports backlog only.

Backlog is a good signal for scaling up, but a poor one for scaling down because both an idle fleet and a busy fleet will report zero backlog.

HPA uses backlog as its scale up signal and slot utilization as its scale down signal specifically to address this problem.

The `temporal` trigger cannot see slot utilization, so backlog alone still scales a busy, empty-queue version down. Add a second trigger whose query filters on the tokens above, or set a `scaleDown` stabilization window when that metric is unavailable.

Querying Temporal directly has its own cost. Every poll is an API call, and those calls share a per-namespace rate limit:

```
FrontendGlobalWorkerDeploymentReadRPS = 50  # per namespace, evenly distributed across frontend instances
```

For a namespace with N task queues × M worker-deployment-versions = K ScaledObjects, every scaler query costs one API call per trigger. Two things query the scaler: KEDA at `pollingInterval`, and the HPA independently at its own sync period (15s by default). Setting `useCachedMetrics: true` (defaults to `false`) on the trigger serves the HPA from KEDA's polled value, so `pollingInterval` alone determines how often Temporal is queried. The budget below assumes one trigger per ScaledObject with caching enabled:

| ScaledObjects | Poll every 30s | Poll every 10s | Poll every 5s |
|-----------|----------------|----------------|---------------|
| 50        | 1.7 RPS (3%)   | 5 RPS (10%)    | 10 RPS (20%)  |
| 250       | 8 RPS (17%)    | 25 RPS (50%)   | 50 RPS (100%) |
| 1500      | 50 RPS (100%)  | exceeds limit  | exceeds limit |


If you are using KEDA with Temporal Cloud and hitting the API rate limit described above, you will need to contact your Temporal Cloud account team to discuss increasing the rate limits.

## KEDA example configuration

> **Warning**: Do not install KEDA into a cluster that already runs prometheus-adapter. KEDA's metrics-apiserver takes over the `external.metrics.k8s.io` APIService.

Here is an example KEDA ScaledObject configuration (snipped for brevity).

**Controller Helm values**: `ScaledObject` must be added to the allow-list, which lists `HorizontalPodAutoscaler` only by default.
```yaml
workerResourceTemplate:
  allowedResources:
    - kinds: ["HorizontalPodAutoscaler"]
      apiGroups: ["autoscaling"]
      resources: ["horizontalpodautoscalers"]
    - kinds: ["ScaledObject"]
      apiGroups: ["keda.sh"]
      resources: ["scaledobjects"]
```

This entry serves two purposes: it is the validating webhook's allow-list and generates the RBAC the controller needs to create `ScaledObject`s.

**TriggerAuthentication**: KEDA takes the Temporal Cloud API key as a parameter named `apiKey`, never as trigger metadata.
```yaml
apiVersion: keda.sh/v1alpha1
kind: TriggerAuthentication
metadata:
  name: keda-trigger-auth-temporal
  namespace: default
spec:
  secretTargetRef:
    - parameter: apiKey
      name: temporal-cloud-api-key
      key: api-key
```

This maps `apiKey` onto an existing secret whose key is `api-key`, so the same credential can serve the workers, the controller, and the scaler.

**WorkerResourceTemplate** (`examples/wrt-keda.yaml`): the empty string is the opt-in sentinel for the three identifiers the controller owns.
```yaml
apiVersion: temporal.io/v1alpha1
kind: WorkerResourceTemplate
spec:
  workerDeploymentRef:
    name: helloworld
  template:
    apiVersion: keda.sh/v1alpha1
    kind: ScaledObject
    spec:
      scaleTargetRef: {}
      minReplicaCount: 1
      maxReplicaCount: 3
      pollingInterval: 10
      triggers:
        - type: temporal
          authenticationRef:
            name: keda-trigger-auth-temporal
          metadata:
            endpoint: us-east-1.aws.api.temporal.io:7233
            taskQueue: default/helloworld
            queueTypes: activity
            targetQueueSize: "5"
            namespace: ""
            workerDeploymentName: ""
            workerDeploymentBuildId: ""
```

Leave `namespace`, `workerDeploymentName`, and `workerDeploymentBuildId` empty. The controller fills them in for each version, and the webhook rejects a template that sets them.

A new version registers with the Temporal server only when its workers poll, so at 0 replicas its rollout stalls. Keep `minReplicaCount` at 1 or higher unless the template's `versionStatuses` leaves out `Inactive`. To scale to zero:

- **Every version:** set `versionStatuses: [Ramping, Current, Draining]`. A new version has no ScaledObject until it ramps or becomes current, so it runs one replica and registers first.
- **Draining versions only:** give them a separate template with `versionStatuses: [Draining]` and `minReplicaCount: 0`. See [Splitting autoscalers by status](worker-resource-templates.md#splitting-autoscalers-by-status).

Either way, the controller leaves a Draining version at 0, and KEDA scales it back up when its pinned workflows have tasks.

To also scale on a cluster metric such as slot utilization, add a trigger whose query uses the tokens above. [examples/wrt-keda-prometheus.yaml](../examples/wrt-keda-prometheus.yaml) pairs the temporal trigger with a Prometheus query. KEDA takes the trigger that asks for more replicas.

## Vertical scaling with VPA

HPA and KEDA change how many pods a worker deployment version runs. A VerticalPodAutoscaler (VPA) changes how much CPU and memory each pod requests, based on observed usage. They can run together; see [Combining VPA with HPA or KEDA](#combining-vpa-with-hpa-or-keda).

A `WorkerResourceTemplate` attaches one VPA to each versioned Deployment through `spec.targetRef: {}`. [Example: VerticalPodAutoscaler per worker version](worker-resource-templates.md#example-verticalpodautoscaler-per-worker-version) covers installing VPA, adding it to `workerResourceTemplate.allowedResources`, and how the reference is injected.

### VPA prerequisites

- The `WorkerDeployment` pod template (`spec.deployment.template`) must set non-zero `resources.requests.cpu` and `resources.requests.memory` on the worker container. Without them the pod is BestEffort, and adding requests changes its QoS class, which an in-place resize cannot do, so VPA evicts the pod instead. The helloworld demo sets no requests.
- When using `updateMode: InPlaceOrRecreate`, you need Kubernetes 1.33+, where the `InPlacePodVerticalScaling` feature gate is on by default, and VPA 1.4+. If you are using VPA 1.4, you must enable the VPA `InPlaceOrRecreate` feature gate; it is on by default from 1.5. See [In-place updates][vpa-in-place].

### How VPA treats a worker version

Each rendered VPA is a separate object with its own usage history and checkpoint, so a new version starts with no recommendation. Until it has one, pods run with the requests in the `WorkerDeployment` pod template. Early recommendations are based on little data; `minAllowed` and `maxAllowed` bound them.

VPA changes the resources of running pods, not the `WorkerDeployment` pod template. A resize does not produce a new Build ID or start a rollout, and the controller does not revert it. The controller removes a rendered VPA when it deletes the versioned Deployment.

By default, the `WorkerResourceTemplate` renders the same VPA for every version, so one `updateMode` applies to the current version and to draining versions alike. To use a different `updateMode` for draining versions, create two templates with different `spec.versionStatuses`. See [Selecting versions by status](worker-resource-templates.md#selecting-versions-by-status).

| `updateMode` | What it does | When to use it for workers |
|---|---|---|
| `Off` | Writes recommendations and never changes pods | To review recommendations before applying them |
| `Initial` | Sets requests when a pod is created, and never touches running pods | When running workers must never be disturbed. New pods of the version, for example from a scale-up or a reschedule, get the new size |
| `Recreate` | Evicts a pod whose requests are outside the recommended range, so it is recreated at the new size | Rarely: an eviction stops the worker, and activities that do not finish during its shutdown are retried per their retry policy |
| `InPlaceOrRecreate` | Resizes the running pod, and evicts it when an in-place resize is not possible | To resize long-lived pods, such as a draining version kept up for pinned workflows |
| `InPlace` | Resizes the running pod and never evicts; retries later instead (alpha in VPA 1.7.0, needs the VPA `InPlace` feature gate) | When an eviction is never acceptable |

> **Warning**: `Initial` applies the recommendation only when a pod is created. A new version's pods are created before its VPA has a recommendation, so they keep the pod template's requests. Only pods added later, from a scale-up or a reschedule, get the recommended size. Use `InPlaceOrRecreate`, or set the pod template's requests close to real usage.

`Auto` is deprecated in the VPA API; use `Recreate`.

> **Note**: By default the VPA updater only changes pods of a Deployment with at least 2 replicas (`--min-replicas=2`), and this applies to in-place resizes too. A version running one pod, such as a draining version scaled down to one replica, is skipped. Set `updatePolicy.minReplicas: 1` on the VPA to include it. The alternative is the cluster-wide updater flag `--in-place-skip-disruption-budget` (beta), which skips this check for in-place resizes when no container's resize policy requires a restart. With `minReplicas: 1`, an eviction (in `Recreate`, or the fallback of `InPlaceOrRecreate`) takes the version's only pod down until it is replaced.

### Combining VPA with HPA or KEDA

VPA [should not run with an HPA on the same resource metric][vpa-limits]. When both react to CPU, VPA raises a pod's CPU request, the HPA sees utilization (usage divided by request) fall and removes replicas, and the remaining pods use more CPU again. KEDA `cpu` and `memory` triggers create the same kind of HPA.

| Horizontal scaler | VPA `controlledResources` |
|---|---|
| HPA on External metrics such as backlog or slot utilization (`examples/wrt-hpa-backlog.yaml`), or the KEDA `temporal` trigger (`examples/wrt-keda.yaml`) | `cpu` and `memory` |
| HPA on CPU utilization (`examples/wrt-hpa.yaml`), or a KEDA `cpu` trigger | `memory` only |
| HPA on memory utilization, or a KEDA `memory` trigger | `cpu` only |

Set `controlledResources` under `resourcePolicy.containerPolicies`.

### VPA example configuration

**WorkerResourceTemplate** (`examples/wrt-vpa.yaml`): one VPA per version, resized in place, with bounds on the recommendation.
```yaml
apiVersion: temporal.io/v1alpha1
kind: WorkerResourceTemplate
spec:
  workerDeploymentRef:
    name: helloworld
  template:
    apiVersion: autoscaling.k8s.io/v1
    kind: VerticalPodAutoscaler
    spec:
      targetRef: {}
      updatePolicy:
        updateMode: InPlaceOrRecreate
        minReplicas: 1
      resourcePolicy:
        containerPolicies:
          - containerName: "*"
            minAllowed:
              cpu: 100m
              memory: 128Mi
            maxAllowed:
              cpu: "2"
              memory: 2Gi
            controlledResources: ["cpu", "memory"]
```

[vpa-in-place]: https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/features.md#in-place-updates-inplaceorrecreate
[vpa-limits]: https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/known-limitations.md

## References

- [Temporal Cloud OpenMetrics](https://docs.temporal.io/cloud/metrics/openmetrics) — endpoint and opt-in labels
* [Temporal Worker Performance Tuning](https://docs.temporal.io/develop/worker-performance) — explanation of tunable Worker performance knobs
- [prometheus-adapter README](https://github.com/kubernetes-sigs/prometheus-adapter/blob/master/README.md) — `metrics-relist-interval` and discovery window semantics
- [prometheus-adapter externalmetrics.md](https://github.com/kubernetes-sigs/prometheus-adapter/blob/master/docs/externalmetrics.md) — external rules, `namespaced: false` for cluster-scoped metrics
- [Prometheus HTTP API: `/api/v1/series`](https://prometheus.io/docs/prometheus/latest/querying/api/#finding-series-by-label-matchers) — series discovery semantics
- [Prometheus scrape config: `honor_timestamps`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#scrape_config) — preserving source timestamps
- [KEDA Temporal scaler](https://keda.sh/docs/latest/scalers/temporal/) — trigger metadata and authentication parameters
- [KEDA Prometheus scaler](https://keda.sh/docs/latest/scalers/prometheus/) — query-string trigger used with per-version tokens
- [KEDA ScaledObject specification](https://keda.sh/docs/latest/reference/scaledobject-spec/) — `pollingInterval`, `cooldownPeriod`, and HPA `behavior` overrides
- [kedacore/keda#7672](https://github.com/kedacore/keda/pull/7672) — Worker Deployment Version support in the Temporal scaler, released in KEDA 2.20.0
- [VPA installation](https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/installation.md) — the recommender, updater, and admission controller
- [VPA in-place updates](https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/features.md#in-place-updates-inplaceorrecreate) — `InPlaceOrRecreate` and `InPlace` requirements and fallback behavior
- [VPA known limitations](https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/known-limitations.md) — VPA with an HPA on the same resource metric
- [Temporal Cloud service regions](https://docs.temporal.io/cloud/regions) — regional gRPC endpoints
