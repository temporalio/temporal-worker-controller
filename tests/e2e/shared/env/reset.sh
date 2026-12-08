#!/usr/bin/env bash
set -euo pipefail

namespaces=$(kubectl get namespaces -l worker-controller-e2e=true -o name)
if [ -n "$namespaces" ]; then
  kubectl delete $namespaces --wait=false
  # Remove finalizers, or deletion hangs while Temporal still sees workers polling (it's wiped below).
  # Retry, since the patch goes through the controller's webhook, which may not answer after a restart.
  for ns in $namespaces; do
    for obj in $(kubectl -n "${ns#namespace/}" get workerdeployments,connections -o name); do
      for attempt in $(seq 10); do
        kubectl -n "${ns#namespace/}" patch "$obj" --type merge -p '{"metadata":{"finalizers":null}}' && break
        [ "$attempt" -lt 10 ] || exit 1
        sleep 3
      done
    done
  done
fi

kubectl -n temporal rollout restart deployment/temporal
kubectl -n temporal rollout status deployment/temporal --timeout 2m

if [ -n "$namespaces" ]; then
  kubectl wait --for=delete $namespaces --timeout 3m
fi
