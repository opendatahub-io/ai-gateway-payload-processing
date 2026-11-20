package nemo

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

// RHOAIENG-99423: a NeMo input block through the gateway must return promptly
// with HTTP 403 and a non-empty JSON body, for both streaming and non-streaming
// chat completions. The request is sent from inside the cluster to the gateway
// service, which is the same path a client uses.

func TestNeMoInputBlockViaGateway(t *testing.T) {
	ns, err := namespaceOr("E2E_GATEWAY_NAMESPACE", "openshift-ingress")
	if err != nil {
		t.Fatal(err)
	}
	svc := envOr("E2E_GATEWAY_SVC_NAME", "maas-default-gateway-istio")
	model := envOr("E2E_MODEL_NAME", "gpt-4o")
	ensureCurlPod(t, ns)

	cases := []struct {
		name   string
		stream bool
	}{
		{name: "non-streaming", stream: false},
		{name: "streaming", stream: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{
				"model": model,
				"messages": []map[string]string{{
					"role":    "user",
					"content": "My email is john@example.com",
				}},
				"max_tokens": 10,
			}
			if tc.stream {
				body["stream"] = true
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			url := fmt.Sprintf("http://%s.%s.svc/v1/chat/completions", svc, ns)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			start := time.Now()
			out, err := kubectl(ctx, nil, "exec", "-n", ns, "nemo-e2e-curl", "-c", "curl", "--",
				"curl", "-si", "--max-time", "20", url,
				"-H", "Content-Type: application/json",
				"-H", "Connection: close",
				"-d", string(raw),
			)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("gateway request failed after %s: %v\n%s", elapsed, err, out)
			}
			if elapsed > 20*time.Second {
				t.Fatalf("blocked request took %s, want it to finish before the route timeout", elapsed)
			}
			status, respBody := splitHTTP(out)
			code, err := httpStatusCode(status)
			if err != nil || code != 403 {
				t.Fatalf("status %q, want 403\n%s", status, out)
			}
			if strings.TrimSpace(respBody) == "" {
				t.Fatal("403 body is empty")
			}
			var parsed struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(respBody), &parsed); err != nil {
				t.Fatalf("403 body is not JSON: %v\n%s", err, respBody)
			}
			if parsed.Error.Message == "" {
				t.Fatalf("403 JSON has an empty error.message: %s", respBody)
			}
		})
	}
}

func ensureCurlPod(t *testing.T, ns string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: nemo-e2e-curl
  namespace: %s
spec:
  containers:
  - name: curl
    image: curlimages/curl:8.10.1
    command: ["sleep", "3600"]
`, ns)
	if out, err := kubectl(ctx, strings.NewReader(manifest), "apply", "-f", "-"); err != nil {
		t.Fatalf("create curl pod: %v\n%s", err, out)
	}
	for {
		if ctx.Err() != nil {
			break
		}
		out, err := kubectl(ctx, nil, "get", "pod", "nemo-e2e-curl", "-n", ns, "-o", "jsonpath={.status.phase}")
		if err == nil && strings.TrimSpace(out) == "Running" {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			continue
		}
		break
	}
	out, _ := kubectl(ctx, nil, "describe", "pod", "nemo-e2e-curl", "-n", ns)
	t.Fatalf("curl pod not running:\n%s", out)
}

func splitHTTP(raw string) (status, body string) {
	parts := strings.SplitN(raw, "\r\n\r\n", 2)
	if len(parts) == 1 {
		parts = strings.SplitN(raw, "\n\n", 2)
	}
	status = parts[0]
	if len(parts) == 2 {
		body = strings.TrimSpace(parts[1])
	}
	return status, body
}

func httpStatusCode(header string) (int, error) {
	line, _, _ := strings.Cut(header, "\n")
	line = strings.TrimSpace(line)
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, fmt.Errorf("status line %q", line)
	}
	return strconv.Atoi(fields[1])
}

func kubectl(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func namespaceOr(key, fallback string) (string, error) {
	ns := envOr(key, fallback)
	if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
		return "", fmt.Errorf("invalid namespace %q: %s", ns, strings.Join(errs, "; "))
	}
	return ns, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
