#!/usr/bin/env bash
# Runs Cost Intelligence for Argo CD on a laptop, with made-up costs.
#
#   scripts/demo.sh up     create the demo cluster and print the Argo CD URL and login
#   scripts/demo.sh down   delete the demo cluster and its kubeconfig file
#
# "up" creates its own k3d cluster and installs Argo CD, the mock OpenCost from this repository and
# the published chart and images, then three sample applications, two of them in one namespace.
# The mock prices the pods that run with made-up prices, multiplied by 100, and serves two weeks of
# history that is older than the applications. None of the figures are real costs.
#
# It needs Docker, k3d, kubectl and Helm. It never changes your current kubectl context: the
# cluster's kubeconfig goes to its own file. Argo CD listens on 127.0.0.1 only.
#
# Settings, all optional:
#   DEMO_CLUSTER     name of the k3d cluster (default cost-intel-demo)
#   DEMO_PORT        local port of the Argo CD UI (default 8090)
#   DEMO_KUBECONFIG  where the cluster's kubeconfig is written (default ~/.kube/cost-intel-demo.yaml)
set -euo pipefail

# The release workflow checks that CHART_VERSION matches the release tag.
CHART_VERSION=0.2.0
ARGOCD_VERSION=v3.6.3
PODINFO_VERSION=6.17.0

CLUSTER=${DEMO_CLUSTER:-cost-intel-demo}
PORT=${DEMO_PORT:-8090}
KUBECONFIG_FILE=${DEMO_KUBECONFIG:-$HOME/.kube/$CLUSTER.yaml}
CHART=oci://ghcr.io/octopusdeploy/charts/cost-intelligence-argocd
MOCK_URL=https://raw.githubusercontent.com/OctopusDeploy/cost-intelligence-argocd/v$CHART_VERSION/deploy/mock-opencost.yaml
ARGOCD_URL=https://raw.githubusercontent.com/argoproj/argo-cd/$ARGOCD_VERSION/manifests/install.yaml
# Goes into a JSON patch as it is, so keep it free of double quotes, backslashes and newlines.
BANNER="Demo: every cost here is made up by a mock OpenCost. Install a real OpenCost before you rely on the figures."

STARTED=$(date +%s)
STEP_STARTED=$STARTED

fail() {
  echo "Error: $*" >&2
  exit 1
}

step() {
  local now
  now=$(date +%s)
  if [ -n "${STEP_NAME:-}" ]; then
    printf '    done in %ss\n' "$((now - STEP_STARTED))"
  fi
  STEP_NAME=$1
  STEP_STARTED=$now
  printf '==> %s\n' "$1"
}

kc() {
  kubectl --kubeconfig "$KUBECONFIG_FILE" "$@"
}

cluster_exists() {
  k3d cluster list "$CLUSTER" >/dev/null 2>&1
}

preflight() {
  local tool
  for tool in docker k3d kubectl helm; do
    command -v "$tool" >/dev/null 2>&1 || fail "$tool is not installed. The demo needs Docker, k3d, kubectl and Helm."
  done
  docker info >/dev/null 2>&1 || fail "Docker is not running."
  if cluster_exists; then
    fail "a k3d cluster called $CLUSTER already exists. Remove it with '$0 down', or pick another name with DEMO_CLUSTER."
  fi
  # up writes this file and down deletes it, so never take over one that is already there.
  if [ -e "$KUBECONFIG_FILE" ]; then
    fail "$KUBECONFIG_FILE already exists. Remove it, or pick another path with DEMO_KUBECONFIG."
  fi
  if (exec 3<>"/dev/tcp/127.0.0.1/$PORT") 2>/dev/null; then
    fail "port $PORT is in use. Pick another one with DEMO_PORT."
  fi
}

create_cluster() {
  # No Traefik, service load balancer or metrics-server: the demo doesn't use them. Argo CD's UI is
  # a NodePort mapped to 127.0.0.1 only, and the cluster's API too.
  k3d cluster create "$CLUSTER" \
    --api-port 127.0.0.1:0 \
    --no-lb \
    --port "127.0.0.1:$PORT:30080@server:0:direct" \
    --k3s-arg "--disable=traefik@server:0" \
    --k3s-arg "--disable=servicelb@server:0" \
    --k3s-arg "--disable=metrics-server@server:0" \
    --kubeconfig-update-default=false \
    --kubeconfig-switch-context=false \
    --wait
  mkdir -p "$(dirname "$KUBECONFIG_FILE")"
  (umask 077 && k3d kubeconfig get "$CLUSTER" >"$KUBECONFIG_FILE")
  # Port 0 lets Docker pick a free port, but k3d writes the 0 into the kubeconfig.
  local api
  api=$(docker port "k3d-$CLUSTER-server-0" 6443/tcp | head -1)
  kc config set-cluster "k3d-$CLUSTER" --server "https://$api" >/dev/null
}

install_argocd() {
  kc create namespace argocd
  # The demo signs in with the admin password, so Dex and the ApplicationSet controller are not needed.
  kc apply --server-side -n argocd -f "$ARGOCD_URL" >/dev/null
  kc scale deployment argocd-dex-server argocd-applicationset-controller -n argocd --replicas=0
  # Plain HTTP on 127.0.0.1 spares the browser warning of a self-signed certificate. The chart's hook
  # restarts argocd-server, which picks these up.
  kc patch configmap argocd-cmd-params-cm -n argocd --type merge -p '{"data":{"server.insecure":"true"}}'
  kc patch configmap argocd-cm -n argocd --type merge -p "{\"data\":{\"ui.bannercontent\":\"$BANNER\",\"ui.bannerpermanent\":\"true\"}}"
  kc patch service argocd-server -n argocd --type merge \
    -p '{"spec":{"type":"NodePort","ports":[{"name":"http","port":80,"protocol":"TCP","targetPort":8080,"nodePort":30080},{"name":"https","port":443,"protocol":"TCP","targetPort":8080}]}}'
  kc apply -f "$MOCK_URL" >/dev/null
  kc rollout status statefulset/argocd-application-controller -n argocd --timeout=5m
  kc rollout status deployment/argocd-repo-server -n argocd --timeout=5m
}

# application NAME NAMESPACE REPLICAS CPU MEMORY
application() {
  cat <<EOF
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: $1
  namespace: argocd
  labels:
    cost-intel-demo: "true"
spec:
  project: default
  source:
    repoURL: https://stefanprodan.github.io/podinfo
    chart: podinfo
    targetRevision: $PODINFO_VERSION
    helm:
      releaseName: $1
      valuesObject:
        replicaCount: $3
        resources:
          requests:
            cpu: $4
            memory: $5
        podAnnotations:
          cost-intel-demo: made-up-costs
  destination:
    server: https://kubernetes.default.svc
    namespace: $2
  syncPolicy:
    automated: {}
    syncOptions:
      - CreateNamespace=true
---
EOF
}

deploy_samples() {
  # demo-storefront and demo-checkout share demo-shop, so its cost splits between two applications.
  {
    application demo-storefront demo-shop 2 250m 256Mi
    application demo-checkout demo-shop 1 100m 128Mi
    application demo-reports demo-reports 1 500m 512Mi
  } | kc apply -f - >/dev/null
}

install_chart() {
  local password
  # A bounded read: tr on an endless /dev/urandom dies of SIGPIPE under pipefail.
  password=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
  helm install cost-intelligence-argocd "$CHART" \
    --kubeconfig "$KUBECONFIG_FILE" \
    --version "$CHART_VERSION" \
    --namespace cost-intelligence --create-namespace \
    --set namespace.create=false \
    --set postgres.auth.password="$password" \
    --wait --timeout 10m >/dev/null
  # The chart's hook restarts argocd-server, but doesn't fail when it can't. Plain HTTP needs the
  # restart, so do it here too and wait for it.
  kc rollout restart deployment/argocd-server -n argocd >/dev/null
  kc rollout status deployment/argocd-server -n argocd --timeout=5m
}

# with_timeout runs a command and kills it after the given seconds, as timeout(1) would; not every
# macOS has timeout. The watcher's output goes nowhere, so a $(...) around this doesn't wait for it.
with_timeout() {
  local secs=$1 pid watcher status
  shift
  "$@" &
  pid=$!
  (sleep "$secs" && kill "$pid") >/dev/null 2>&1 &
  watcher=$!
  status=0
  wait "$pid" 2>/dev/null || status=$?
  kill "$watcher" 2>/dev/null || true
  wait "$watcher" 2>/dev/null || true
  # 143 is 128 + SIGTERM: the watcher killed it.
  [ "$status" -ne 143 ] || echo "$1 didn't answer within ${secs}s" >&2
  return "$status"
}

# measured_samples prints how many sample applications have a cost. It fails, with the error on
# stderr, when the database can't be read.
measured_samples() {
  # kubectl, not kc: a function would run in a subshell, and killing that leaves kubectl running.
  # shellcheck disable=SC2016 # expanded by the container's shell
  with_timeout 30 kubectl --kubeconfig "$KUBECONFIG_FILE" exec postgres-0 -n cost-intelligence -- \
    sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tA -c "$1"' sh \
    "SELECT count(DISTINCT application_name) FROM cost_actuals WHERE application_name LIKE 'demo-%';"
}

# wait_for_costs waits until all three sample applications have a cost, from the backend's startup
# backfill or a sync. OpenCost needs five minutes of data for a namespace, so the first tries find none.
# The database is up once the chart is installed, so checks that keep failing stop the wait at once.
wait_for_costs() {
  local deadline=$(($(date +%s) + 20 * 60)) failures=0 count
  # A global, so on_exit removes it however up ends.
  ERR_FILE=$(mktemp)
  while :; do
    if count=$(measured_samples 2>"$ERR_FILE"); then
      failures=0
      [ "$count" = 3 ] && break
    else
      failures=$((failures + 1))
      if [ "$failures" -ge 6 ]; then
        echo "The database couldn't be read six times in a row. The last error:" >&2
        cat "$ERR_FILE" >&2
        fail "couldn't check for the first costs. Check: kubectl --kubeconfig $KUBECONFIG_FILE get pods -n cost-intelligence"
      fi
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      fail "the sample applications had no cost after 20 minutes. Check: kubectl --kubeconfig $KUBECONFIG_FILE logs deployment/cost-intelligence-argocd -n cost-intelligence"
    fi
    sleep 10
  done
}

on_exit() {
  local status=$?
  rm -f "${ERR_FILE:-}"
  [ "$status" -ne 0 ] || return 0
  # Preflight found no cluster with this name, so one there now is this run's. Without the kubeconfig
  # file, down refuses to delete it, so name the k3d command instead.
  if [ -f "$KUBECONFIG_FILE" ]; then
    echo "The demo didn't finish. Remove what it created with: $0 down" >&2
  elif cluster_exists; then
    echo "The demo didn't finish. Remove the cluster it created with: k3d cluster delete $CLUSTER" >&2
  fi
}

up() {
  preflight
  # From here on a failure leaves a half-built cluster, which blocks the next up.
  trap on_exit EXIT
  step "Creating the k3d cluster $CLUSTER"
  create_cluster
  step "Installing Argo CD $ARGOCD_VERSION and the mock OpenCost"
  install_argocd
  step "Deploying the sample applications"
  deploy_samples
  step "Installing Cost Intelligence $CHART_VERSION"
  install_chart
  step "Waiting for the first costs (OpenCost needs five minutes of data)"
  wait_for_costs
  step "Ready"

  local password
  password=$(kc get secret argocd-initial-admin-secret -n argocd -o jsonpath='{.data.password}' | base64 --decode)
  cat <<EOF

Ready in $(($(date +%s) - STARTED))s.

  Argo CD:   http://127.0.0.1:$PORT
  Username:  admin
  Password:  $password

Open demo-storefront, demo-checkout or demo-reports and choose the Cost Intelligence tab. The
cluster-wide pages are under Cost Intelligence in the left-hand menu.

Every figure is made up: the mock OpenCost prices the pods with invented prices, multiplied by 100,
and its two weeks of history are older than the applications.

kubectl:   kubectl --kubeconfig $KUBECONFIG_FILE get pods -A
Remove it: $0 down
EOF
}

down() {
  # Only a cluster up created: its kubeconfig file names that cluster and nothing else. This keeps
  # a DEMO_CLUSTER left in the shell from deleting a cluster of the same name that isn't the demo.
  if [ ! -f "$KUBECONFIG_FILE" ]; then
    fail "$KUBECONFIG_FILE doesn't exist, so $CLUSTER isn't known as the demo cluster. If it is, delete it with 'k3d cluster delete $CLUSTER'."
  fi
  if [ "$(kubectl config get-contexts --kubeconfig "$KUBECONFIG_FILE" -o name 2>/dev/null)" != "k3d-$CLUSTER" ]; then
    fail "$KUBECONFIG_FILE names other clusters than k3d-$CLUSTER, so nothing was deleted."
  fi
  if cluster_exists; then
    k3d cluster delete "$CLUSTER"
  else
    echo "No k3d cluster called $CLUSTER."
  fi
  rm -f "$KUBECONFIG_FILE"
}

case "${1:-}" in
  up) up ;;
  down) down ;;
  *)
    echo "Usage: $0 up|down" >&2
    exit 2
    ;;
esac
