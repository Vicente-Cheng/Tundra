# Contributing to Tundra

Run the following commands from the repository root. See the
[installation guide](docs/installation.md#install-from-source) to try a local build.

Use Go 1.24 and Kubebuilder v4. After changing API or RBAC markers, run
`make generate manifests` and commit the generated files, including the chart
updates. `make test` runs envtest with Kubernetes 1.37.

```sh
make generate manifests build test
helm lint --strict charts/tundra
helm template tundra charts/tundra --namespace tundra-system --include-crds
```

## Pull request checks

GitHub Actions checks the controller, generated files, Helm chart, and
single-node NFSv3 behavior on pull requests, pushes to `main`, and manual
runs. For each non-merge commit in a pull request, CI also checks the
`type(scope): subject` format, a short body, and the author's DCO sign-off.
It warns if the body reaches 100 characters.

On Linux amd64, run these commands to use the same tool versions as CI.

```sh
ci/install-tool.sh golangci-lint
ci/install-tool.sh helm
ci/install-tool.sh kubeconform
make lint
PATH="$PWD/bin:$PATH" ci/check-chart.sh
```

Sign each commit with `git commit -s` to certify the
[Developer Certificate of Origin](https://developercertificate.org/).

- [Run the NFS tests and understand the CI matrix](docs/testing.md)
- [Publish controller images and verify releases](docs/releases.md)
