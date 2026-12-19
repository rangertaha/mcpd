#!/bin/sh
# Starts a throwaway k3s cluster in Docker for the Kubernetes integration
# tests, runs them, and removes the cluster. Local use only.
set -eu
name=mcpd-k3s-test
image=${K3S_IMAGE:-rancher/k3s:v1.33.4-k3s1}
dir=$(mktemp -d)
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$dir"' EXIT
docker rm -f "$name" >/dev/null 2>&1 || true
docker run -d --name "$name" --privileged -p 127.0.0.1::6443 "$image" server --disable traefik --disable metrics-server >/dev/null
port=$(docker port "$name" 6443/tcp | head -1 | sed 's/.*://')
echo "waiting for k3s on port $port..."
for _ in $(seq 1 90); do
	if docker exec "$name" kubectl get --raw /readyz >/dev/null 2>&1; then break; fi
	sleep 2
done
docker exec "$name" cat /etc/rancher/k3s/k3s.yaml | sed "s#https://127.0.0.1:6443#https://127.0.0.1:$port#" >"$dir/kubeconfig"
docker exec -i "$name" kubectl apply -f - <<'YAML'
apiVersion: v1
kind: Namespace
metadata: {name: mcpd-it}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: echo, namespace: mcpd-it}
spec:
  replicas: 1
  selector: {matchLabels: {app: echo}}
  template:
    metadata: {labels: {app: echo}}
    spec:
      containers:
      - name: app
        image: busybox:1.36
        command: ["sh", "-c", "while true; do echo pong | nc -l -p 8080; done"]
        ports: [{name: http, containerPort: 8080}]
---
apiVersion: v1
kind: Service
metadata: {name: echo, namespace: mcpd-it}
spec:
  selector: {app: echo}
  ports: [{name: web, port: 80, targetPort: http}]
YAML
docker exec "$name" kubectl -n mcpd-it rollout status deploy/echo --timeout=180s
MCPD_K8S_KUBECONFIG="$dir/kubeconfig" go test -count=1 -run Integration -v ./internal/k8scon/
