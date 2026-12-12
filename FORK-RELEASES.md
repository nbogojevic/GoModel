# Build and update the GoModel fork

This fork tracks stable releases from `ENTERPILOT/GoModel` and carries a small patch for `RESPONSE_MODEL_USE_VIRTUAL_ID` (off by default). Keep `origin/main` as an unmodified upstream mirror. Do not merge the fork patch into `main`; reapply the fork commits on top of each new upstream tag.

## Check the checkout

Use the fork checkout, not the `nb-llm` deployment repository. The remotes should look like this:

```text
origin    git@github-personal:nbogojevic/GoModel.git
upstream  git@github-personal:ENTERPILOT/GoModel.git
```

Start with a clean `git status --short`. Install the Go version from `go.mod` and the Node version from `.github/workflows/release.yml`. The NAS does not need these tools.

## Move the patch to a new upstream release

Example: move the `0.2.11` fork patch to upstream `v0.2.12`. The previous fork tag must already exist; before the first release, substitute the old committed fork branch for `previous_fork`.

```bash
previous_base=v0.2.11
previous_fork=fork-v0.2.11-alias.1
next_base=v0.2.12
revision=1
candidate="fork/${next_base}-alias.${revision}"
release_tag="fork-${next_base}-alias.${revision}"

git fetch origin
git fetch upstream tag "$previous_base" tag "$next_base"
# If this is a fresh clone and the previous fork tag is missing:
# git fetch origin tag "$previous_fork"
git merge-base --is-ancestor "$previous_base" "$previous_fork"
git switch -c "$candidate" "$previous_fork"
git rebase --onto "$next_base" "$previous_base"
```

If the rebase stops, inspect `git status` and resolve conflicts with the new upstream code in mind; then `git add` the resolved files and run `git rebase --continue`. Use `git rebase --abort` to abandon the attempt. If upstream already implemented equivalent behavior, verify it before dropping the local patch.

Review the replayed commits and test with the real embedded dashboard:

```bash
git merge-base --is-ancestor "$next_base" HEAD
git range-diff "$previous_base..$previous_fork" "$next_base..HEAD"
git diff --check "$next_base..HEAD"
make frontend
go test ./config ./internal/core ./internal/gateway ./internal/server ./internal/app \
  ./internal/virtualmodels ./internal/responsecache ./internal/testconventions
```

For a release with GoModel configuration or database changes, read the upstream release notes before deploying. Starting from the upstream tag brings in its entire release history; do not cherry-pick upstream fixes one at a time.

To refresh the fork's unmodified `main` separately, use a fast-forward only (no force-push):

```bash
git fetch upstream main
git push origin refs/remotes/upstream/main:refs/heads/main
```

## Build and publish

Push the candidate branch to run `.github/workflows/fork-image.yml` without publishing an image. For the first release, use the same commands with `candidate=feat/virtual-model-response-id` and `release_tag=fork-v0.2.11-alias.1`.

```bash
git push -u origin "$candidate"
gh run list --workflow 'Fork image' --branch "$candidate"
```

Once the branch checks pass and you have reviewed the commit, tag and push **only that tag**:

```bash
git tag -a "$release_tag" -m "GoModel $release_tag" "$candidate"
git push origin "refs/tags/$release_tag"
```

Use the `fork-v` prefix: a plain `v*` tag triggers upstream's release workflow. The fork workflow builds with the upstream Dockerfile and publishes, for example, `ghcr.io/nbogojevic/gomodel:0.2.12-alias.1` for `linux/amd64`, `linux/arm64`, and `linux/arm/v7`. It uses the repository's `GITHUB_TOKEN` and does not deploy anywhere. Never move a published tag: increment `revision` if you need to publish another build of the same upstream release.

Copy the `ghcr.io/nbogojevic/gomodel@sha256:…` reference from the Actions run summary. If the GHCR package is private, configure a read-only package credential for the deployment host before it pulls the image. Use the digest, not a floating tag, for deployment and rollback.

## Optional local image build

Use a **local** Docker context, not `magacin`. Pick the platform you want to test; `--load` builds one platform at a time.

```bash
local_context=default  # change if your local daemon uses a different context
platform=linux/arm64   # change to match the local test machine
make frontend
docker --context "$local_context" buildx build --platform "$platform" --load \
  --build-arg VERSION=local-alias \
  --build-arg COMMIT="$(git rev-parse HEAD)" \
  -t gomodel-fork:local .
```

`make frontend-stub` is fine for Go-only tests but must not be used for images that serve the dashboard. Deploying or replacing the live service on `magacin` is a separate step.
