#!/usr/bin/env bash
# Brings up the e2e environment
#
#   E2E_CLUSTER       kind cluster name (default worker-controller-e2e)
#   E2E_KUBECONFIG    kubeconfig to write (default bin/e2e.kubeconfig), so your own contexts stay as they are
set -euo pipefail

cd "$(dirname "$0")/../../../.."
E2E_CLUSTER=${E2E_CLUSTER:-worker-controller-e2e}
export KUBECONFIG=${E2E_KUBECONFIG:-$PWD/bin/e2e.kubeconfig}
CERT_MANAGER_VERSION=v1.20.1
KEDA_VERSION=2.21.1 # >= 2.20 for the Temporal scaler's per-version (workerDeploymentBuildId) metrics
ENV_DIR=tests/e2e/shared/env

step() { printf '\n==> %s\n' "$*"; }

mkdir -p "$(dirname "$KUBECONFIG")"
if kind get clusters | grep -qx "$E2E_CLUSTER"; then
  step "kind cluster $E2E_CLUSTER exists"
  kind export kubeconfig --name "$E2E_CLUSTER" --kubeconfig "$KUBECONFIG"
else
  step "create kind cluster $E2E_CLUSTER"
  kind create cluster --name "$E2E_CLUSTER" --kubeconfig "$KUBECONFIG" --wait 2m
fi

step "build and load images"
docker build -t temporal-worker-controller:e2e .
docker build -f tests/e2e/shared/worker/Dockerfile -t worker-controller-e2e-worker:e2e .
kind load docker-image temporal-worker-controller:e2e worker-controller-e2e-worker:e2e --name "$E2E_CLUSTER"

step "install cert-manager, KEDA and the Temporal dev server"
helm repo add jetstack https://charts.jetstack.io --force-update >/dev/null
helm repo add kedacore https://kedacore.github.io/charts --force-update >/dev/null
helm upgrade --install cert-manager jetstack/cert-manager --version "$CERT_MANAGER_VERSION" \
  --namespace cert-manager --create-namespace --set crds.enabled=true --wait --timeout 5m
helm upgrade --install keda kedacore/keda --version "$KEDA_VERSION" \
  --namespace keda --create-namespace --wait --timeout 5m
kubectl apply -f "$ENV_DIR/temporal.yaml"
kubectl -n temporal rollout status deployment/temporal --timeout 3m

step "install the controller from helm/"
helm upgrade --install temporal-worker-controller-crds helm/temporal-worker-controller-crds \
  --namespace temporal-system --create-namespace
helm upgrade --install temporal-worker-controller helm/temporal-worker-controller \
  --namespace temporal-system -f "$ENV_DIR/values.yaml"
for _ in $(seq 60); do
  kubectl -n temporal-system get secret webhook-server-cert >/dev/null 2>&1 && break
  sleep 5
done
kubectl -n temporal-system get secret webhook-server-cert >/dev/null
# Restart so the controller serves the webhook with the certificate, and runs the image just loaded.
kubectl -n temporal-system rollout restart deployment/temporal-worker-controller-manager
kubectl -n temporal-system rollout status deployment/temporal-worker-controller-manager --timeout 3m

step "ready: export KUBECONFIG=$KUBECONFIG"
