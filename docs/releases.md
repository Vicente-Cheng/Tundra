# Publishing Tundra

## Controller image publication

CI builds a Linux amd64 controller and imports the image archive into k3s.
After the CSI and direct NFS tests pass, a separate job loads that archive,
checks the revision label, pushes the image to `ghcr.io/<owner>/tundra-controller`, and pulls it
back by digest to verify its image ID. Only the publish job has
`packages: write`. The workflow uses the repository's `GITHUB_TOKEN`.

| Event | Controller image tags |
| --- | --- |
| Push to `main`, manual CI on `main`, or daily CI at 03:17 Taipei time | `sha-<full commit SHA>` and `head` if the revision is still current |
| Push a version tag such as `v1.2.3` or `v1.2.3-rc.1` | The matching version tag only |
| Pull request | Test publication against a temporary registry on the runner. No GHCR push. |

## Select the ArcticWolf release

For Tundra release candidates and stable tags, commit the upstream stable
version and manifest digest together in [ci/arcticwolf-release](../ci/arcticwolf-release).
Use exactly one line with a space between the two fields. Review any change
to this pair before tagging Tundra. To check a proposed version, inspect
the public image and compare its top-level `Digest` with the reviewed pin.

```sh
docker buildx imagetools inspect ghcr.io/polrstorage/arcticwolf:v0.1.0
ci/release-exporter.sh verify
```

The second command prints the digest-qualified reference used by release
tests. A missing tag, registry error or digest mismatch stops the release
before publication. If the upstream tag has moved, investigate the change
and qualify the intended digest before creating a new Tundra tag. Keep the
same pin when promoting a tested candidate.

PR and main NFS tests continue to follow `head`. The PR publication
rehearsal checks that the pinned manifest is accessible and tests the OCI
chart with that digest. It can run before the upstream stable tag exists.
The rehearsal does not establish that the stable tag matches the pin.

## Publish a release

A maintainer chooses the version and pushes a **new Git tag** on a tested
commit. Regular main pushes, schedules and manual runs publish development
images only. A tag such as `v0.1.0-rc.1` creates a prerelease. Use a separate
tag such as `v0.1.0` for the stable release. Use SemVer without build metadata.
To publish from the command line, use the release repository as `origin`.

```sh
git fetch origin main
git log -1 --oneline origin/main
TAG=v0.1.0-rc.1
git tag -a "$TAG" origin/main -m "Tundra $TAG"
git push origin "refs/tags/$TAG"
```

You can also use **Draft a new release** on GitHub. Create a **new tag**
on the tested commit, select **Set as a pre-release** for a release candidate
such as `v0.1.0-rc2`, and publish. The tag creation triggers CI. Editing an
existing release does not trigger another run.

For the command-line example, [CI](../.github/workflows/ci.yml) performs these steps.

1. Run controller, lint and Helm checks. Verify the ArcticWolf tag against
   the committed pin, use its digest for the single-node NFS tests and
   check the recorded test image against the pin before pushing either package.
2. Publish the tested controller as `ghcr.io/vicente-cheng/tundra-controller:v0.1.0-rc.1`
   and verify its digest. The `head` tag stays unchanged.
3. Stage a copy of the chart with version `0.1.0-rc.1`, appVersion
   `v0.1.0-rc.1` and both image digests. Run Helm lint and render checks,
   push to `oci://ghcr.io/vicente-cheng/charts`, then pull
   `charts/tundra` back and compare the archive. The source chart is unchanged.
4. Create a GitHub prerelease with generated notes, the install command,
   the ArcticWolf version, both image references, `tundra-0.1.0-rc.1.tgz` and `SHA256SUMS`.
   Stable tags follow the same process without the prerelease flag.

If GitHub already has a published release for the tag, CI preserves its
title, notes and prerelease setting. It adds the install instructions and
image references once, checks existing assets byte for byte and uploads
only missing files. A conflicting file stops the job before any uploads.
If the release is still a draft, publish it and rerun the failed job.

Only the package job needs `packages: write`. The GitHub Release job has
`contents: write` and runs after the package job succeeds. Both use the
built-in `GITHUB_TOKEN`. After the first release, check the chart and image
package visibility separately before advertising anonymous installs.

If a step fails, inspect the run and rerun failed jobs while the artifacts
are available. A retry verifies existing versions and refuses to replace
different content. If the source or image digests must change, publish a new
version. Pull requests test the OCI round trip in a temporary registry and
simulate GitHub release creation and retries with a local GitHub CLI stub.

## Verify a published release

After the GitHub Release job succeeds, [Verify release](../.github/workflows/verify-release.yml)
runs on a fresh Ubuntu VM with read-only repository access. It downloads the
public chart and checksum from GitHub, pulls the same version from GHCR
without logging in, and compares the archives byte for byte. It checks the
chart version, Git revision, controller tag digest and ArcticWolf digest.
For a new release, the ArcticWolf digest must match the pre-publication run.

The job installs the verified OCI archive on a fresh k3s cluster with the
chart's default images and runs the CSI and direct NFS suites. Starting
with 0.3.0 prereleases, it also checks state storage, lock exclusion and
reclaim after an exporter restart (E34–E36). This catches
missing permissions for public pulls and failures in the published package. A failed check
leaves the release and packages in place.

To repeat the check, open [Verify release](https://github.com/Vicente-Cheng/Tundra/actions/workflows/verify-release.yml),
choose **Run workflow** on `main` and enter a published tag such as
`v0.1.0-rc2`. This runs the current tests against that version without
publishing anything. Pull requests that change the verification workflow,
its script or the shared end-to-end runner test the most recent published
release, including prereleases, when one is available.
