# Release process: the exact-commit pre-tag release gate

`just release` submits the current clean, full `HEAD` commit SHA to `release-request.yml` on `main`. It never creates a local tag or substitutes a newer commit on `main`. It takes no version argument: it reads the newest dated `## [X.Y.Z] - YYYY-MM-DD` heading in `CHANGELOG.md`, prints the version it chose, and dispatches the release request.

Because `internal/web/static/app/` is already committed on `main`, the annotated release tag `vX.Y.Z` points directly at the proven commit SHA.

## Preparing a release

1. Write the release notes in `CHANGELOG.md` under `## [Unreleased]`, or rename `## [Unreleased]` to `## [X.Y.Z] - YYYY-MM-DD` (UTC date, with an empty `## [Unreleased]` section above it).
2. Commit and push to `origin/main` after `just check-ci` passes.
3. Run `just release` with no arguments from a clean checkout on `main`.

## Capability boundaries and CI proof

1. **`eligibility` (`release-request.yml`):** Validates that the workflow runs from `main`, checks `origin/main` ancestry and tag state, and runs `tools/release-gate --dispatch-on-missing`. If no `push` run of `ci.yml` exists for that exact SHA (or a newer push cancelled it), `release-gate` dispatches `ci.yml` once with `sha` in a non-cancelling `CI-release-<sha>` concurrency group and waits for `check` and `web-export` to pass. A failed CI run is never retried.
2. **`prepare-target` (`contents: read`):** Checks out the frozen SHA without publication credentials and verifies `CHANGELOG.md` matches the requested version and passes `scripts/changelog-section.sh`.
3. **`tag-and-release`:** Refuses reruns (`GITHUB_RUN_ATTEMPT != 1`), re-verifies CI proof and `origin/main` ancestry, creates the immutable annotated tag `vX.Y.Z` pointing directly at the frozen SHA (or allows resuming when it already peels to that SHA), and dispatches `release.yml`.
4. **`release.yml`:** Verifies the tag peels to the requested SHA, extracts tag-pinned release notes from `CHANGELOG.md` via `scripts/changelog-section.sh --link-base <url>`, creates the GitHub release, and dispatches `publish.yml` on `main` with `version`, `sha`, and `request_run_id` to build and publish wheels, release archives, Homebrew formula updates, and PyPI packages.

## Read-only inspection after a failure

Never delete or move a tag or run `gh run rerun --failed` after tag creation. Inspect state read-only with:

```console
git ls-remote origin refs/tags/vVERSION 'refs/tags/vVERSION^{}'
gh run list --repo mschulkind-oss/polyclav --workflow release-request.yml --limit 20
gh run list --repo mschulkind-oss/polyclav --workflow release.yml --limit 20
gh run list --repo mschulkind-oss/polyclav --workflow publish.yml --limit 20
gh run view RUN_ID --repo mschulkind-oss/polyclav
gh release view vVERSION --repo mschulkind-oss/polyclav
```
