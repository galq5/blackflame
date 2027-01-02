# Blackflame Helm chart

[Blackflame](https://github.com/galq5/blackflame) is a self-hosted homelab
dashboard: a Flame-compatible startpage with Kubernetes and Docker discovery,
live service status, and a single static binary.

## Install

Helm 3.8 or newer is required.

```sh
helm install blackflame oci://ghcr.io/galq5/blackflame/charts/blackflame \
  --namespace blackflame --create-namespace
```

Then open the dashboard and set an edit password on the first-run setup screen.
Until you do, anyone who can reach the dashboard can set it. To set the password
up front, create a secret with a `password` key before installing:

```sh
kubectl create namespace blackflame
kubectl -n blackflame create secret generic blackflame-auth \
  --from-literal=password='change-me'

helm install blackflame oci://ghcr.io/galq5/blackflame/charts/blackflame \
  --namespace blackflame \
  --set existingSecret=blackflame-auth
```

See [values.yaml](https://github.com/galq5/blackflame/blob/HEAD/deploy/helm/blackflame/values.yaml)
for every option. To install from a clone of the repository, use
`deploy/helm/blackflame` in place of the `oci://` address.

## Upgrade and uninstall

```sh
helm upgrade blackflame oci://ghcr.io/galq5/blackflame/charts/blackflame \
  --namespace blackflame --reuse-values
helm uninstall blackflame --namespace blackflame
```

The PVC with the dashboard data is kept when you uninstall the release, switch
to GitOps mode, or turn persistence off. This also holds for Argo CD, which
reports the app as out of sync while a kept PVC is no longer part of the chart.
Deleting the namespace still deletes the PVC. To remove the data for good:

```sh
kubectl -n blackflame delete pvc blackflame-data
```

Set `persistence.keep=false` to delete the PVC together with the release, or
manage the volume yourself with `persistence.existingClaim`.

## Modes

### UI mode (default)

SQLite is authoritative. The chart creates a `ReadWriteOnce` PVC and mounts it at
`/data`.

```sh
helm install blackflame oci://ghcr.io/galq5/blackflame/charts/blackflame \
  --set mode=ui \
  --set persistence.size=2Gi
```

### GitOps mode

YAML is authoritative and the UI is read-only. Provide the YAML inline or point
to an existing ConfigMap:

```sh
helm install blackflame oci://ghcr.io/galq5/blackflame/charts/blackflame \
  --set mode=gitops \
  --set-file config=blackflame.yaml
```

Start from the
[example config](https://github.com/galq5/blackflame/blob/HEAD/examples/blackflame.yaml).

```sh
helm install blackflame oci://ghcr.io/galq5/blackflame/charts/blackflame \
  --set mode=gitops \
  --set existingConfigMap=blackflame-config
```

The existing ConfigMap must contain a `blackflame.yaml` key.

## Kubernetes discovery

The chart installs a read-only ClusterRole by default (`rbac.create=true`,
`rbac.discovery=true`). After installation, enable Kubernetes discovery in
Settings → Discovery (UI mode) or in the YAML `discovery.kubernetes` block
(GitOps mode).

Set `rbac.widgets=false` if you do not use the Kubernetes widget; this removes
the cluster-wide nodes/pods permissions.

## Base path

To mount the dashboard under a path, set `basePath`:

```sh
helm install blackflame oci://ghcr.io/galq5/blackflame/charts/blackflame \
  --set basePath=/blackflame
```

Health, readiness, and metrics remain available at `/healthz`, `/readyz`, and
`/metrics` on the container port so probes and ServiceMonitors keep working.

## Service

The `service` block accepts `annotations`, `labels`, `nodePort`, and any other
Service spec field except `ports` and `selector`, which the chart sets. For
example, to request a fixed address from Cilium LB IPAM:

```yaml
service:
  type: LoadBalancer
  port: 8080
  annotations:
    lbipam.cilium.io/ips: "192.0.2.10"
```

## Ingress and SSE

If you put the dashboard behind a reverse proxy, disable response buffering for
`/api/v1/events` so status updates stream correctly. For Traefik, add:

```yaml
traefik.ingress.kubernetes.io/router.middlewares: blackflame-no-buffering@kubernetescrd
```

or use your ingress controller's equivalent buffering setting.
