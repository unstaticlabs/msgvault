# Downstream build

Build and release the deployed distribution from
[`unstaticlabs/msgvault`](https://github.com/unstaticlabs/msgvault).
The deployment pins `ghcr.io/unstaticlabs/msgvault` by digest. Its historical
stack name includes the operator's name; that name does not identify a different
source repository.

## Repository roles

| Repository | Role | Local remote |
|---|---|---|
| `kenn-io/msgvault` | Native product and upstream history | `upstream` (fetch only) |
| `unstaticlabs/msgvault` | Integrated distribution, releases and container images | `usl` |
| `ValentinViennot/msgvault` | Personal contribution branches | `valentin` |

Local `main` tracks `usl/main`. An `origin` fetch alias points to the same USL
repository for documentation tools and has pushes disabled. Fetch `upstream/main` to prepare catch-ups in an
isolated branch. Do not use the personal fork as a release source or overwrite
its contribution branches when synchronizing the distribution.

## Integration and release

`main` retains both upstream and downstream ancestry. Bring upstream in with a
merge, resolve overlap in that merge, and keep new compatibility work in separate
commits. Open a pull request against `unstaticlabs/msgvault:main`; do not rebase
published distribution history or push an integration straight to `main`.

```bash
git fetch usl
git fetch upstream
git switch -c codex/upstream-catchup usl/main
git merge --no-ff upstream/main
```

Qualify the combined archive upgrade, source access, MCP contracts and browser
journeys. Tag the approved distribution `v<upstream version>-usl.<n>` after the
pull request passes and merges. The downstream publishing workflows build the
release binaries and `ghcr.io/unstaticlabs/msgvault`. Pin the resulting immutable
image digest in deployment configuration; a published image alone is not proof
of deployment.

## Compatibility ownership

The distribution retains multi-user sign-in and source visibility, calendar
coverage, provider Inbox/read state, related-email grouping and exact-message
Inbox archiving. Prefer native replacements when they preserve those outcomes.
The [0.29.0 integration record](2026-12-upstream-0.29-compatibility.md) describes
the current contracts; earlier records ([December](2026-12-upstream-compatibility.md),
[November](2026-11-upstream-compatibility.md),
[October](2026-10-upstream-compatibility.md)) use historical schema numbers.

Upstream and the distribution number their contracts separately. Follow the
[version number rules](../development.md#version-numbers-in-this-distribution)
in each change and in each integration.

The updater's release owner remains `unstaticlabs`, so a self-update cannot replace
a downstream binary with an upstream build. Pull-request workflows execute the
combined checkout's local reusable workflows. Upstream publishing removal does
not remove the downstream release and image workflows.

`renovate.json` keeps two downstream keys through every upstream merge.
`"forkProcessing": "enabled"` makes Renovate process this fork: the
organization's Renovate app runs on all repositories and, in that mode, skips
forks unless they set this key. `"dependencyDashboard": true` keeps the
Dependency Dashboard on: the shared `github>kenn-io/actions//renovate/release-age`
preset that upstream's file extends turns it off, and a key in `renovate.json`
overrides its presets. When an upstream merge conflicts on these lines, keep
both keys as well as upstream's change.

## Qualify publisher artifacts before tagging

The Release workflow supports a build-only dispatch with an exact commit SHA,
a distinct QA version label and `publish=false`. It builds the same six binary
archives and executes their smokes without creating a remote tag, GitHub Release
or container publication. Windows uses a runner-local QA tag for native version
metadata. A conflicting tag target or a publishing request with `build_ref` is
refused; ordinary tag releases keep exact tag/checkout verification.

```bash
gh workflow run release.yml --repo unstaticlabs/msgvault --ref <candidate-branch> \
  -f tag=v0.23.0-usl.1-qa.20261105 -f build_ref=<full-commit-sha> -F publish=false
```

After this job and the pull-request checks pass, merge the integration and tag
the final source with its normal downstream version. Build-only artifacts are
qualification evidence, not proof that the merged release has been published or
deployed.
