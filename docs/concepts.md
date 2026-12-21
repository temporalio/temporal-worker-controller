# Temporal Worker Controller Concepts

This document defines key concepts and terminology used throughout the Temporal Worker Controller documentation.

## Core Terminology

### Temporal Worker Deployment
A logical grouping in Temporal that represents a collection of workers that are deployed together and should be versioned together. Examples include "payment-processor", "notification-sender", or "data-pipeline-worker". This is a concept within Temporal itself, not specific to Kubernetes. See https://docs.temporal.io/production-deployment/worker-deployments/worker-versioning for more details.

**Key characteristics:**
- Identified by a unique worker deployment name (e.g., "staging/payment-processor")
- Can have multiple concurrent worker versions running simultaneously
- Versions of a Worker Deployment are identified by Build IDs (e.g., "v1.5.1", "v1.5.2")
- Temporal routes workflow executions to appropriate worker versions based on the `RoutingConfig` of the Worker Deployment that the versions are in.

### `WorkerDeployment` CRD
The Kubernetes Custom Resource Definition that manages one Temporal Worker Deployment. This is the primary resource you interact with when using the Temporal Worker Controller.

> **Note:** This CRD was named `TemporalWorkerDeployment` in Chart Version v0.25.0 and earlier. In Chart Version v0.27.0, no new `TemporalWorkerDeployment`
> resources can be created, and existing ones must be migrated to `WorkerDeployment`. See the [CRD rename migration guide](migration-crd-rename.md).
> The old `TemporalWorkerDeployment` CRD will be removed in a future release.

**Key characteristics:**
- One `WorkerDeployment` Custom Resource per Temporal Worker Deployment
- Manages the lifecycle of all versions for that worker deployment
- Defines rollout strategies, resource requirements, and connection details
- Controller creates and manages multiple Kubernetes `Deployment` resources based on this spec

The actual Kubernetes `Deployment` resources that run worker pods. The controller automatically creates these - you don't manage them directly.

**Key characteristics:**
- Multiple Kubernetes `Deployment` resources per `WorkerDeployment` Custom Resource (one per version, or one per [worker group](#worker-groups) per version)
- Named with the pattern: `{worker-deployment-name}-{build-id}` (e.g., `staging/payment-processor-v1.5.1`). With worker groups, `{worker-deployment-name}-{group}-{build-id}-{hash}`
- Each runs a specific version of your worker code

### Key Relationship
**One `WorkerDeployment` Custom Resource → Multiple Kubernetes `Deployment` resources (managed by controller)**

Make changes to the spec of your `WorkerDeployment` Custom Resource, and the controller handles all the underlying Kubernetes `Deployment` resources for different versions.

## Version States

Worker deployment versions progress through various states during their lifecycle:

### NotRegistered
The version has been specified in the `WorkerDeployment` custom resource but hasn't been registered with Temporal yet. This typically happens when:
- The worker pods are still starting up
- There are connectivity issues to Temporal
- The worker code has errors preventing registration

### Inactive
The version is registered with Temporal but isn't automatically receiving any new workflow executions through the Worker Deployment's `RoutingConfig`. This is the initial state for new versions before they are promoted via Versioning API calls. Inactive versions can receive workflow executions via `VersioningOverride` only.

### Ramping
The version is receiving a percentage of new workflow executions. If managed by a Progressive rollout, the percentage gradually increases according to the configured rollout steps. If the rollout is Manual, the user is responsible for setting the ramp percentage and ramping version.

### Current
The current version receives all new workflow executions except those routed to the Ramping version. This is the "stable" version that handles the majority of traffic - all new workflows not being ramped to a newer version, plus all existing AutoUpgrade workflows running on the task queues in this Worker Deployment.

### Draining
The version is no longer receiving new workflow executions but may still be processing existing workflows.

### Drained
All Pinned workflows on this version have completed. The version is ready for cleanup according to the sunset configuration.

## Rollout Strategies

### Manual Strategy
Requires explicit human intervention to promote versions. New versions remain in the `Inactive` state until manually promoted.

**Use cases:**
- Advanced deployment scenarios that are not supported by the other strategies (eg. user wants to do custom testing and validation before making changes to how workflow traffic is routed)

### AllAtOnce Strategy
Immediately routes 100% of new workflow executions to the target version once it's healthy and registered.

**Use cases:**
- Non-production environments
- Low-risk deployments
- When you want immediate cutover without gradual rollout

### Progressive Strategy
Gradually increases the percentage of new workflow executions routed to the new version according to configured steps.

**Use cases:**
- Production deployments where you want to validate new versions gradually
- When you want automated rollouts with built-in safety checks
- Deployments that benefit from canary analysis

## Configuration Concepts

### Worker Options
Configuration for the controller's Temporal connection and worker-version identity:
- **connectionRef**: A reference to the connection resource. Use `name` for a `Connection` in the same namespace, or `objectRef` to reference a `Connection` or a cluster-scoped [`ClusterConnection`](cluster-connection.md).
- **temporalNamespace**: The Temporal namespace to connect to
- **unsafeCustomBuildID**: Optionally overrides the auto-generated Build ID. When set, pod template changes trigger rolling updates of the existing version instead of new-version rollouts, so workers running different code can share one Build ID — if workflow code changes while the ID stays constant, Pinned workflows may execute on workers with incompatible code. Only use it with a reliable external change-detection scheme (for example, hashing workflow sources in CI).

Note that the logical Temporal deployment name is not configurable: the controller always derives it from the Kubernetes namespace and `WorkerDeployment` name (see [TEMPORAL_DEPLOYMENT_NAME](#temporal_deployment_name)).

**How `connectionRef` changes are applied.**

A change to `connectionRef` does not create a new version. The controller applies
the new `Connection` to the current and target versions only. Deprecated versions
(Draining and Drained) keep the connection they were created with.

Note: the old `Connection` CR and its referenced Secret must not be deleted while
any deprecated version still uses them.

### Rollout Configuration
Defines how new versions are promoted:
- **strategy**: Manual, AllAtOnce, or Progressive
- **steps**: For Progressive strategy, defines ramp percentages and pause durations
- **gate**: Optional workflow that must succeed on all task queues in the target Worker Deployment Version before promotion continues. Gate can receive an input payload:
  - `workflowType`: The workflow name/type to execute for validation
  - `input`: Inline JSON object passed as the first workflow argument
  - `inputFrom`: Reference to a `ConfigMap` or `Secret` key whose contents are JSON; passed as the first workflow argument

Notes on gate inputs:
- Exactly one of `input` or `inputFrom` may be set.
- The value must be a JSON object (not a string containing JSON).
- Large/sensitive payloads should use `inputFrom.secretKeyRef` or split into smaller documents.

### Rollback Configuration
Defines when a return to a previous version is treated as a rollback:
- **detectionWindowDuration**: How recently a previously-current version must have stopped being current for a return to it to be treated as a rollback. A rollback routes all traffic to that version at once, without following the rollout steps or waiting for the gate. Defaults to `1h`, or to the controller-wide `rollback.defaultDetectionWindowDuration` Helm value when set; `0s` turns rollback detection off. See [Rollback Strategy](configuration.md#rollback-strategy)

### Sunset Configuration
Defines how Drained versions are cleaned up:
- **scaledownDelay**: How long to wait after a version has been Drained before scaling pods to zero
- **deleteDelay**: How long to wait after a version has been Drained before deleting the Kubernetes `Deployment`

> **NOTE**: Versions superseded before ever becoming Current or Ramping remain Inactive in Temporal;
> they never acquire a drainage timestamp. The controller retires these versions after
> their Deployment has fully scaled to zero, visibility reports no running pinned workflows,
> and Temporal accepts the normal version deletion request. The drainage-based sunset delays
> do not apply to these unused versions.

### Template
The pod template used for the target version of this worker deployment. Similar to the pod template used in a standar Kubernetes `Deployment`, but managed by the controller.

### Worker Groups
Named groups of workers in one `WorkerDeployment`, set with `spec.workerGroups` in place of `spec.deployment`. Each group has its own Kubernetes `Deployment` spec, so its own pod template, replicas and placement. All groups share the Worker Deployment name and Build ID, so they belong to one Worker Deployment Version and roll out together. See [Worker Groups](worker-groups.md).

## Environment Variables

The controller automatically sets these environment variables for all worker pods:

### TEMPORAL_ADDRESS
The host and port of the Temporal server, derived from the `Connection` custom resource.
The worker must connect to this Temporal endpoint, but since this is user provided and not controller generated, the user does not necessarily need to access this env var to get that endpoint if it already knows the endpoint another way.

### TEMPORAL_NAMESPACE
The Temporal namespace the worker should connect to, from `spec.workerOptions.temporalNamespace`.
The worker must connect to this Temporal namespace, but since this is user provided and not controller generated, the user does not necessarily need to access this env var to get that namespace if it already knows the namespace another way.

### TEMPORAL_DEPLOYMENT_NAME
The worker deployment name in Temporal, auto-generated from the `WorkerDeployment` name and Kubernetes namespace.
The worker *must* use this to configure its `worker.DeploymentOptions`.

### TEMPORAL_WORKER_BUILD_ID
The build ID for this specific version, derived from the container image tag and hash of the target pod template.
The worker *must* use this to configure its `worker.DeploymentOptions`.

### TEMPORAL_WORKER_GROUP
The name of the pod's [worker group](worker-groups.md). Set only when the `WorkerDeployment` uses `spec.workerGroups`.
The worker can use this to choose which task queues to poll.

### Custom names

To fit your own naming rules, set the Helm value `envVarPrefix` (or run the controller with `--worker-env-var-prefix`).
The controller then puts that prefix in front of every variable it injects, including the TLS and API key ones.
With `envVarPrefix: ACME_`, workers get `ACME_TEMPORAL_ADDRESS`, `ACME_TEMPORAL_NAMESPACE`, `ACME_TEMPORAL_DEPLOYMENT_NAME`, `ACME_TEMPORAL_WORKER_BUILD_ID` and so on.

- The prefix may contain letters, digits and underscores, and must start with a letter or underscore. The controller does not start with any other value.
- The Temporal SDKs' environment configuration reads the default `TEMPORAL_*` names, so a worker using a prefix has to read the prefixed names itself.
- If your pod template already sets a variable with one of the controller's names, the controller's value replaces it.
- The prefix is stored on each version's Deployment, not on its build ID. If that Deployment is deleted and recreated after the prefix changed, the same image gets the new names. A worker built for the old names can be moved back by setting the old prefix again, or by reading both names.
- A changed prefix applies to versions deployed after the change. Each running version keeps the names it was created with, including when the controller later updates its connection settings or rolls out a pod template change under a fixed `unsafeCustomBuildID`. Deploy a new build ID to move a version to the new names.

## Resource Management Concepts

### Rainbow Deployments
The pattern of running multiple versions of the same service simultaneously. Running multiple versions of your workers simultaneously is essential for supporting Pinned workflows in Temporal, as Pinned workflows must continue executing on the worker version they started on.

### Version Lifecycle Management
The automated process of:
1. Registering new versions with Temporal
2. Gradually routing traffic to new versions
3. Cleaning up resources for drained versions

### Controller-Managed Resources
Resources that are created, updated, and deleted automatically by the controller:
- `WorkerDeployment` custom resources, to update their status
- Kubernetes `Deployment` resources for each version
- Labels and annotations for tracking and management
