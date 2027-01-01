# Releasing

## Pre-release checks

Run the full local check suite before tagging:

```sh
make test
make test-js
make race
make vet
make smoke
```

`make smoke` builds the container and runs `scripts/smoke-container.sh`,
which verifies UI mode (writable SQLite, login, item creation, export) and
GitOps mode (read-only YAML, write rejection, read-only root filesystem). CI
runs the same container smoke test on every push and pull request.

## Upgrade notes

The `.goreleaser.yaml` release header documents required upgrade notes in
GitHub release bodies. Migration `00002` binds sessions to the active
credential and invalidates pre-migration sessions once on first upgrade;
users must log in again after upgrading. Keep this note in release notes
until all supported upgrade paths include migration `00002`.

Releases are cut by pushing a semver tag:

```sh
git tag v0.1.0
git push origin v0.1.0
```

The `Release` workflow then:

- builds the binaries with GoReleaser and creates the GitHub release;
- builds a multi-arch image (`amd64`, `arm64`, `arm/v7`), pushes it to
  GHCR and Docker Hub, and signs it;
- once the image is published, packages the Helm chart with the tag version and
  pushes it to GHCR as an OCI artifact.

The chart version and `appVersion` are taken from the tag, so `v0.1.0`
publishes image tags `0.1.0` and chart version `0.1.0`.

## One-time setup

### Docker Hub

1. Create a Docker Hub access token with read/write permissions.
2. Add the repository secrets `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN`
   (Settings → Secrets and variables → Actions).

Images are published as `docker.io/<DOCKERHUB_USERNAME>/blackflame`. Without
both secrets the image job fails before it pushes anything, and the chart is not
published either.

### GHCR

No extra account or secret is needed: the workflow logs in with the
`GITHUB_TOKEN` that GitHub creates for each run. It publishes two packages:

- the image, `ghcr.io/galq5/blackflame`;
- the chart, `ghcr.io/galq5/blackflame/charts/blackflame`.

After the first release, check that both are public (package settings → Change
visibility). Until then users cannot pull the image and Artifact Hub cannot read
the chart. A public package cannot be made private again.

### Artifact Hub

Artifact Hub does not host charts; it indexes an existing Helm repository.
After the first chart release:

1. Sign in at <https://artifacthub.io>.
2. Open the control panel and choose **Add repository**.
3. Select **Helm charts** and use the OCI URL:
   `oci://ghcr.io/galq5/blackflame/charts/blackflame`.
4. Save. Artifact Hub indexes the chart and picks up new versions
   automatically.

The package page is built from the chart itself: `README.md`, and the license,
links, and screenshots in the `Chart.yaml` annotations. Changes show up with the
next chart version.

OCI repositories are registered one chart at a time. If you publish more
charts, add a separate Artifact Hub repository for each.

To earn the Verified Publisher badge, push an `artifacthub-repo.yml` file
containing the repository ID from the Artifact Hub control panel to the
special `artifacthub.io` tag:

```sh
oras push ghcr.io/galq5/blackflame/charts/blackflame:artifacthub.io \
  --config /dev/null:application/vnd.cncf.artifacthub.config.v1+yaml \
  artifacthub-repo.yml:application/vnd.cncf.artifacthub.repository-metadata.layer.v1.yaml
```

```yaml
repositoryID: <id-from-artifact-hub>
owners:
  - name: <artifact-hub-username>
    email: <artifact-hub-email>
```

## Installing a release

```sh
docker pull ghcr.io/galq5/blackflame:0.1.0

helm install blackflame \
  oci://ghcr.io/galq5/blackflame/charts/blackflame \
  --version 0.1.0
```

The chart defaults to the GHCR image. To use the Docker Hub image instead:

```sh
helm install blackflame \
  oci://ghcr.io/galq5/blackflame/charts/blackflame \
  --version 0.1.0 \
  --set image.repository=docker.io/<DOCKERHUB_USERNAME>/blackflame
```
