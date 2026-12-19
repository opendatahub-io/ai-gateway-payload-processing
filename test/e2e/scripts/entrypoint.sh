#!/bin/bash
# Entrypoint for the E2E test container image.
# Used by the RHOAI shift-left Jenkins pipeline via `podman run`.
#
# Environment variables:
#   KUBECONFIG               - Path to kubeconfig file (mounted by Jenkins)
#   E2E_LABEL_FILTER         - Ginkgo label filter (e.g. "smoke", "tier1", "tier1 || tier2")
#   E2E_JUNIT_REPORT         - JUnit report path (default: /results/results_e2e_xunit.xml)
#   E2E_NS                   - Test namespace (default: bbr-e2e)
#   E2E_GATEWAY_NAMESPACE    - Gateway namespace (default: default)
#   E2E_GATEWAY_NAME         - Gateway name (default: e2e-gateway)
#   E2E_SIMULATOR_ENDPOINT   - Simulator IP/host (set by setup-kind.sh; no default)
#   E2E_GATEWAY_SVC_NAME     - Gateway k8s service name (default: <gateway-name>-istio)
#   E2E_SIMULATOR_VALIDATE_KEYS - Enable key validation tests (true/false)

set -euo pipefail

REPORT_PATH="${E2E_JUNIT_REPORT:-/results/results_e2e_xunit.xml}"

# Ensure the report directory exists.
mkdir -p "$(dirname "$REPORT_PATH")"

# Validate kubeconfig.
if [[ -z "${KUBECONFIG:-}" ]]; then
    echo "ERROR: KUBECONFIG environment variable is not set."
    echo "Mount a kubeconfig file and set KUBECONFIG to its path."
    exit 1
fi

if [[ ! -f "$KUBECONFIG" ]]; then
    echo "ERROR: KUBECONFIG file not found at: $KUBECONFIG"
    exit 1
fi

echo "Verifying cluster connectivity..."
if ! oc cluster-info --request-timeout=10s >/dev/null 2>&1; then
    echo "ERROR: Cannot connect to the cluster. Check KUBECONFIG."
    exit 1
fi
echo "Cluster connectivity OK."

# Set KUBECTL_BIN so Go tests use oc consistently with this script.
export KUBECTL_BIN=oc

# Ensure ExternalModel CRD is installed (required for E2E tests).
if ! oc get crd externalmodels.maas.opendatahub.io >/dev/null 2>&1; then
    echo "ExternalModel CRD not found, installing..."
    oc apply -f https://raw.githubusercontent.com/opendatahub-io/models-as-a-service/refs/heads/main/deployment/base/maas-controller/crd/bases/maas.opendatahub.io_externalmodels.yaml
    echo "ExternalModel CRD installed."
else
    echo "ExternalModel CRD already installed."
fi

# Ensure inference.opendatahub.io CRDs are installed.
if ! oc get crd externalproviders.inference.opendatahub.io >/dev/null 2>&1; then
    echo "Installing inference.opendatahub.io CRDs..."
    oc apply -f /e2e/crds/
    echo "inference.opendatahub.io CRDs installed."
else
    echo "inference.opendatahub.io CRDs already installed."
fi

# ─── Simulator ───────────────────────────────────────────────────────────────
# If E2E_SIMULATOR_ENDPOINT is not set, deploy llm-katan in echo mode with a
# TLS proxy sidecar inside the cluster on HTTPS port 8443. The Kind CI path
# starts the simulator as a Docker container instead (see setup-kind.sh).
#
# NOTE: These E2E tests validate payload translation (API format conversion),
# not TLS or auth credential forwarding specifically. TLS is enabled because
# the controller rejects plaintext with any non-empty auth type (CWE-319).
# Auth/TLS validation is covered by controller unit tests.
SIMULATOR_DEPLOYED=false
SIMULATOR_NS="${E2E_GATEWAY_NAMESPACE:-default}"

if [[ -z "${E2E_SIMULATOR_ENDPOINT:-}" ]]; then
    echo "Generating self-signed TLS certificates for simulator..."
    CERT_DIR="$(mktemp -d)"
    openssl req -x509 -newkey rsa:2048 -nodes -days 7 -subj "/CN=ipp-e2e-ca" \
        -keyout "$CERT_DIR/ca.key" -out "$CERT_DIR/ca.crt" 2>/dev/null
    openssl req -newkey rsa:2048 -nodes -subj "/CN=ipp-e2e" \
        -addext "subjectAltName=DNS:*.sslip.io,DNS:llm-katan-simulator,DNS:llm-katan-simulator.${SIMULATOR_NS}.svc,DNS:llm-katan-simulator.${SIMULATOR_NS}.svc.cluster.local" \
        -keyout "$CERT_DIR/server.key" -out "$CERT_DIR/server.csr" 2>/dev/null
    openssl x509 -req -days 7 -in "$CERT_DIR/server.csr" \
        -CA "$CERT_DIR/ca.crt" -CAkey "$CERT_DIR/ca.key" -CAcreateserial \
        -copy_extensions copy -out "$CERT_DIR/server.crt" 2>/dev/null

    echo "Creating TLS Secret and CA ConfigMap for simulator..."
    oc create secret tls e2e-simulator-tls -n "$SIMULATOR_NS" \
        --cert="$CERT_DIR/server.crt" --key="$CERT_DIR/server.key" \
        --dry-run=client -o yaml | oc apply -f -
    oc create configmap e2e-ca-bundle -n "$SIMULATOR_NS" \
        --from-file=ca-certificates.crt="$CERT_DIR/ca.crt" \
        --dry-run=client -o yaml | oc apply -f -

    echo "Creating TLS proxy script ConfigMap..."
    oc create configmap e2e-tls-proxy-script -n "$SIMULATOR_NS" \
        --from-file=tls-proxy.py=/e2e/manifests/tls-proxy.py \
        --dry-run=client -o yaml | oc apply -f -

    echo "Deploying llm-katan simulator to namespace ${SIMULATOR_NS}..."
    oc apply -n "$SIMULATOR_NS" -f /e2e/manifests/simulator.yaml
    echo "Waiting for simulator to be ready..."
    oc rollout status deployment/llm-katan-simulator -n "$SIMULATOR_NS" --timeout=180s
    SIMULATOR_IP="$(oc get svc llm-katan-simulator -n "$SIMULATOR_NS" -o jsonpath='{.spec.clusterIP}')"
    export E2E_SIMULATOR_ENDPOINT="$SIMULATOR_IP"
    echo "Simulator ready at ${SIMULATOR_IP}:8443 (HTTPS)"
    SIMULATOR_DEPLOYED=true
    rm -rf "$CERT_DIR"
fi

cleanup_simulator() {
    if [[ "$SIMULATOR_DEPLOYED" == "true" ]]; then
        echo "Cleaning up llm-katan simulator..."
        oc delete -n "$SIMULATOR_NS" -f /e2e/manifests/simulator.yaml --ignore-not-found --timeout=30s || true
    fi
}
trap cleanup_simulator EXIT

# Build test arguments.
TEST_ARGS=(
    -test.v
    -ginkgo.v
    -test.count=1
    -test.timeout=10m
    "-ginkgo.junit-report=$REPORT_PATH"
)

if [[ -n "${E2E_LABEL_FILTER:-}" ]]; then
    TEST_ARGS+=("-ginkgo.label-filter=$E2E_LABEL_FILTER")
    echo "Label filter: $E2E_LABEL_FILTER"
fi

echo "Running E2E tests..."
echo "Report: $REPORT_PATH"
echo ""

# Run the compiled test binary.
# Not using exec so the EXIT trap can clean up the simulator.
/e2e/e2e-tests.test "${TEST_ARGS[@]}"
