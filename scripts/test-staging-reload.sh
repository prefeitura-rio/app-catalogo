#!/usr/bin/env bash
set -euo pipefail

export KUBECONFIG
KUBECONFIG=$(mktemp)
cluster="catalogo-ci-${GITHUB_RUN_ID:-$$}-${GITHUB_RUN_ATTEMPT:-1}"
trap 'kind delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG"; rm -f "$KUBECONFIG"' EXIT
kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --wait 2m
# O contexto esperado pelo script aponta só para o kind, em um kubeconfig descartável.
kubectl config rename-context "kind-$cluster" gke_rj-superapp-staging_us-central1_application

helm install argo-rollouts argo-rollouts --repo https://argoproj.github.io/argo-helm \
  --version 2.40.5 --namespace argo-rollouts --create-namespace --wait --timeout 3m
helm install reloader reloader --repo https://stakater.github.io/stakater-charts \
  --version 2.2.20 --namespace reloader --create-namespace --wait --timeout 3m \
  --set reloader.isArgoRollouts=true --set reloader.reloadStrategy=annotations

kubectl apply -f scripts/testdata/staging-reload.yaml
rollout=(kubectl -n catalogo)
"${rollout[@]}" wait rollout/catalogo --for=jsonpath='{.status.phase}'=Healthy --timeout=90s
selector='{.spec.selector.rollouts-pod-template-hash}'
stable=$("${rollout[@]}" get svc/catalogo -o "jsonpath=$selector")
test -n "$stable"

"${rollout[@]}" patch configmap/demo-reload --type=merge -p '{"data":{"DEMO":"after"}}'
"${rollout[@]}" wait rollout/catalogo --for=jsonpath='{.status.pauseConditions[0].reason}'=BlueGreenPause --timeout=90s
preview=$("${rollout[@]}" get svc/catalogo-preview -o "jsonpath=$selector")
test -n "$preview" && test "$preview" != "$stable"
test "$("${rollout[@]}" get svc/catalogo -o "jsonpath=$selector")" = "$stable"

EXPECTED_PREVIEW_HASH="$preview" python3 -B -m scripts.promote_staging reload
test "$("${rollout[@]}" get svc/catalogo -o "jsonpath=$selector")" = "$preview"
