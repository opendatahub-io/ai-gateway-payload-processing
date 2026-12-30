#!/bin/bash
# E2E testing orchestrator script for AI Gateway Payload Processing.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
KUBECTL="${KUBECTL_BIN:-kubectl}"

PAYLOAD_PROCESSING_IMAGE="${PAYLOAD_PROCESSING_IMAGE:-quay.io/opendatahub/ai-gateway-payload-processing:latest}"
PAYLOAD_PROCESSING_E2E_IMAGE="${PAYLOAD_PROCESSING_E2E_IMAGE:-quay.io/opendatahub/ai-gateway-payload-processing-e2e:latest}"

# ─── Simulator ───────────────────────────────────────────────────────────────
# If E2E_SIMULATOR_ENDPOINT is not set, deploy llm-katan in echo mode with
# native TLS (--tls-cert/--tls-key) inside the cluster on HTTPS port 8000.
# This handles the Konflux CI path where the simulator is not pre-deployed.
SIMULATOR_DEPLOYED=false
SIMULATOR_NS="${E2E_GATEWAY_NAMESPACE:-default}"

if [[ -z "${E2E_SIMULATOR_ENDPOINT:-}" ]]; then
    echo "E2E_SIMULATOR_ENDPOINT not set, deploying llm-katan simulator..."

    CERT_DIR="$(mktemp -d)"
    echo "Generating self-signed TLS certificates for simulator..."
    openssl req -x509 -newkey rsa:2048 -nodes -days 7 -subj "/CN=ipp-e2e-ca" \
        -keyout "$CERT_DIR/ca.key" -out "$CERT_DIR/ca.crt" 2>/dev/null
    openssl req -newkey rsa:2048 -nodes -subj "/CN=ipp-e2e" \
        -addext "subjectAltName=DNS:*.sslip.io,DNS:llm-katan-simulator,DNS:llm-katan-simulator.${SIMULATOR_NS}.svc,DNS:llm-katan-simulator.${SIMULATOR_NS}.svc.cluster.local" \
        -keyout "$CERT_DIR/server.key" -out "$CERT_DIR/server.csr" 2>/dev/null
    openssl x509 -req -days 7 -in "$CERT_DIR/server.csr" \
        -CA "$CERT_DIR/ca.crt" -CAkey "$CERT_DIR/ca.key" -CAcreateserial \
        -copy_extensions copy -out "$CERT_DIR/server.crt" 2>/dev/null

    echo "Creating TLS Secret and CA ConfigMap for simulator..."
    $KUBECTL create secret tls e2e-simulator-tls -n "$SIMULATOR_NS" \
        --cert="$CERT_DIR/server.crt" --key="$CERT_DIR/server.key" \
        --dry-run=client -o yaml | $KUBECTL apply -f -
    $KUBECTL create configmap e2e-ca-bundle -n "$SIMULATOR_NS" \
        --from-file=ca-certificates.crt="$CERT_DIR/ca.crt" \
        --dry-run=client -o yaml | $KUBECTL apply -f -

    echo "Deploying llm-katan simulator to namespace ${SIMULATOR_NS}..."
    $KUBECTL apply -n "$SIMULATOR_NS" -f "$PROJECT_ROOT/test/e2e/manifests/simulator.yaml"
    echo "Waiting for simulator to be ready..."
    $KUBECTL rollout status deployment/llm-katan-simulator -n "$SIMULATOR_NS" --timeout=180s
    SIMULATOR_IP="$($KUBECTL get svc llm-katan-simulator -n "$SIMULATOR_NS" -o jsonpath='{.spec.clusterIP}')"
    E2E_SIMULATOR_ENDPOINT="$SIMULATOR_IP"
    export E2E_SIMULATOR_ENDPOINT
    echo "Simulator ready at ${SIMULATOR_IP}:8000 (HTTPS)"
    SIMULATOR_DEPLOYED=true
    rm -rf "$CERT_DIR"
fi

cleanup_simulator() {
    if [[ "$SIMULATOR_DEPLOYED" == "true" ]]; then
        echo "Cleaning up llm-katan simulator..."
        $KUBECTL delete -n "$SIMULATOR_NS" -f "$PROJECT_ROOT/test/e2e/manifests/simulator.yaml" --ignore-not-found --timeout=30s || true
    fi
}
trap cleanup_simulator EXIT

echo "================================================"
echo "Payload Processing E2E Testing"
echo "================================================"
echo "Test Configuration:"
echo "  E2E Simulator Endpoint: $E2E_SIMULATOR_ENDPOINT"
echo "  Payload Processing Image: $PAYLOAD_PROCESSING_IMAGE"
echo "  Payload Processing E2E Image: $PAYLOAD_PROCESSING_E2E_IMAGE"
echo "================================================"

echo "Checking simulator connectivity..."
if [[ "$SIMULATOR_DEPLOYED" == "true" ]]; then
    # The Konflux runner may have no route to the test cluster's Service IPs.
    "$KUBECTL" get --request-timeout=10s --raw \
        "/api/v1/namespaces/${SIMULATOR_NS}/services/https:llm-katan-simulator:https/proxy/health" >/dev/null
elif ! curl --silent --fail --insecure --max-time 10 --output /dev/null \
    --write-out "HTTP %{http_code} | time: %{time_total}s | ip: %{remote_ip}\n" \
    "https://${E2E_SIMULATOR_ENDPOINT}:8000/health"; then
    echo "Simulator is NOT reachable at https://${E2E_SIMULATOR_ENDPOINT}:8000/health"
    echo "Payload Processing E2E Testing Failed"
    exit 1
fi
echo "Simulator is reachable"

#  TODO: Add Deployment and E2E tests
