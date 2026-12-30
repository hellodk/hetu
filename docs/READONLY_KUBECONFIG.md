# Swap `/tmp/hetu-kubeconfig` for a Read-Only ServiceAccount Kubeconfig

Do **not** run Hetu with a cluster-admin kubeconfig outside local testing.

## 1. Apply the Read-Only ServiceAccount & RBAC

```bash
kubectl create namespace hetu --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f deploy/k8s/readonly-sa.yaml
```

*(Note: `readonly-sa.yaml` grants strictly `get`/`list`/`watch` — no `create`/`update`/`patch`/`delete`, no `pods/exec`, and no `secrets` values.)*

## 2. Generate a Scoped Kubeconfig

```bash
SERVER=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')
CA=$(kubectl -n hetu get secret hetu-readonly-token -o jsonpath='{.data.ca\.crt}')
TOKEN=$(kubectl -n hetu get secret hetu-readonly-token -o jsonpath='{.data.token}' | base64 -d)

cat <<EOF > ~/.kube/hetu-readonly.kubeconfig
apiVersion: v1
kind: Config
clusters:
  - name: hetu-cluster
    cluster:
      server: ${SERVER}
      certificate-authority-data: ${CA}
contexts:
  - name: hetu-readonly
    context:
      cluster: hetu-cluster
      user: hetu-readonly
current-context: hetu-readonly
users:
  - name: hetu-readonly
    user:
      token: ${TOKEN}
EOF
chmod 600 ~/.kube/hetu-readonly.kubeconfig
```

## 3. Switch Hetu & Remove `/tmp/hetu-kubeconfig`

Update `.env`:

```env
KUBECONFIG=/home/dk/.kube/hetu-readonly.kubeconfig
```

Then restart and clean up:

```bash
docker compose up -d collector analyzer
rm -f /tmp/hetu-kubeconfig
```
