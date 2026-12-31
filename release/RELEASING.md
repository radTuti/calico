# Releasing Calico

> [!IMPORTANT]
> These instructions apply only to this branch. For older releases, refer to the
> instructions in the corresponding `release-vX.Y` branch.

This is a runbook. Work through it top to bottom. Each step has:

- **Run:** what to do.
- **Check:** how to tell it worked. Don't move on until it passes.
- **If it fails:** what is safe to do next.

Steps tagged **Manual** need a person: a web UI, a CI button, or a judgement
call.

Commands run from the repo root unless a step says otherwise. Replace `vX.Y.Z`
with the version being released and `release-vX.Y` with its release branch.

## Pick a path

> [!NOTE]
> These are separate tasks, done at different times.

- **Cut a release branch:** once per minor version, ahead of its `vX.Y.0`
  release. See [Cut the release branch](#cut-the-release-branch).
- **Release a version (`vX.Y.0` or a patch):** its `release-vX.Y` branch must
  already exist. See [Release](#release).
- **Build a hashrelease:** a pre-release build of one commit, for testing. See
  [Hashrelease](#hashrelease).

## Cut the release branch

Once per minor version, ahead of its `vX.Y.0` release. This creates
`release-vX.Y` from `master`. It also tags the commit that moves `master` on to
`vX.Y+1.0`, and opens a PR for it.

Opening that PR needs write access to `projectcalico/calico`, through
`gh auth login` or a token in `GITHUB_TOKEN`.

1. **Run:** see what the cut will do, without acting.

   ```sh
   git checkout master && git pull origin master
   make -C release build
   release/bin/release branch cut --plan
   ```

   **Check:** the plan lists the steps from `create-derived` to `open-bump-pr`.
2. **Run:** cut the branch.

   ```sh
   make create-release-branch
   ```

   **Check:** `git ls-remote origin release-vX.Y 'vX.Y+1.0-*'` prints the new
   branch and the dev tag, and a PR that sets `master` to `vX.Y+1.0` is open.

   **If it fails:** fix the cause, run `git switch -f master`, then run it again.
   Work that is already on the remote is not repeated. To skip a step on purpose,
   pass `--skip <step>` to `release/bin/release branch cut`; `--help` lists the
   step names.
3. **Run (Manual):** approve the PR. It merges by itself once its checks pass.
   Merge it soon: until then, `master` and `release-vX.Y` hold the same version.
   Don't squash it, since the dev tag is on its commit.

   **Check:** this prints the dev tag. The cut is finished.

   ```sh
   git checkout master && git pull --tags origin master
   git tag --merged master 'vX.Y+1.0-*'
   ```

   **If it prints nothing:** the PR was squashed, so its tag is not on `master`.
   Run `make create-release-branch` once more. It tags `master` with the next dev
   tag and does nothing else.

   > [!WARNING]
   > Don't run the cut again once the tag is on `master`. That would cut
   > `release-vX.Y+1`.
4. **Run (Manual):** on the [milestones
   page](https://github.com/projectcalico/calico/milestones), create
   `Calico vX.Y+1.0`. Move the open PRs from `Calico vX.Y.0` into it. Leave
   `Calico vX.Y.0` open.

## Release

Work through these in order.

### Before you start

You need:

- Write access to `projectcalico/calico`, and a GitHub token for it in
  `GITHUB_TOKEN`.
- Push access to the Calico image registries (Quay, Docker Hub, and
  `gcr.io/projectcalico-org` with its regional mirrors).
- For a `vX.Y.0` release: membership of the Project Calico team on Launchpad,
  with an uploaded GPG identity whose secret key you hold.

The official build and publish run in CI, which already holds these credentials.
You need them for the steps you run yourself.

> [!TIP]
> Check these often in the week leading up to the release.

1. **Run (Manual):** clear the milestone. On the [milestones
   page](https://github.com/projectcalico/calico/milestones), create the next
   one (`Calico vX.Y.Z+1`, or `Calico vX.Y+1.0` for a `vX.Y.0` release) if it
   doesn't exist. Merge each open PR in `Calico vX.Y.Z`, or move it and any open
   issue to the next milestone.

   **Check:**

   ```sh
   gh pr list -R projectcalico/calico --search 'milestone:"Calico vX.Y.Z"'
   ```

   This prints nothing.
2. **Run:** confirm no cherry-pick PR for this release is still open.

   **Check:**

   ```sh
   gh pr list -R projectcalico/calico --label cherry-pick-candidate \
     --base release-vX.Y
   ```

   This lists none you need. For a `vX.Y.0` release, use `--base master`.
3. **Run (Manual):** confirm CI is green on the target branch.
4. **Run:** open the release notes PR early, so review isn't on the critical path.

   > [!IMPORTANT]
   > Ensure this is done to avoid last-minute delays.
   > See [Release notes](#release-notes) for guidance.

### 1. Prepare the release

1. **Run:** check that the branch is ready. The build makes the same checks
   before it starts, so this only finds problems early.

   ```sh
   git checkout release-vX.Y && git pull origin release-vX.Y
   PLAN=true make release
   ```

   This checks that the charts and manifests all name `vX.Y.Z`, that the commit
   is pushed and holds its release notes, that `vX.Y.Z` is not a tag on another
   commit, and that the OpenStack PPA exists. It builds nothing.

   **Check:** no step says `Will fail`, except `prep-build` while the commit has
   no release notes, the PPA is missing or the milestone is still open. Steps 2 to
   4 fix those.

   **If it fails:** fix the cause and run it again.
2. **Run (Manual):** get the [release notes](#release-notes) PR approved. The
   build stops without the notes. Then pick the branch to release from:

   - `build-vX.Y.Z`, the PR's own branch: leave the PR open until the release is
     published. Commits that land on `release-vX.Y` meanwhile stay out of the
     release.
   - `release-vX.Y`: merge the PR now. The release holds everything on the branch
     up to the commit you pick.

   **Check:** this prints the notes. Use the branch you picked.

   ```sh
   git fetch origin build-vX.Y.Z
   git show FETCH_HEAD:release-notes/vX.Y.Z-release-notes.md
   ```

3. **Run (Manual):** for a `vX.Y.0` release only, create a Calico X.Y.x PPA in
   Launchpad, named `calico-X.Y`. The build stops without it.
4. **Run (Manual):** close the `Calico vX.Y.Z` milestone. Move anything still
   open in it to the next milestone first.

   **Check:** this prints `Calico vX.Y.Z`.

   ```sh
   gh api 'repos/projectcalico/calico/milestones?state=closed&per_page=100' \
     --jq '.[].title' | grep -x 'Calico vX.Y.Z'
   ```

### 2. Build and publish

1. **Run (Manual):** in CI, find the commit to release, on the branch you picked.
   It must include the release notes. Confirm its tests passed. Then start the official
   release job on it ("Publish official release"). The job runs `make release`,
   `make release-publish`, `make publish-openstack`, then
   `make postrelease-checks`.

   **Check:**
   - The job passed.
   - `gh release view vX.Y.Z -R projectcalico/calico` shows a published
     release with its assets. It is marked latest only if it is newer than the
     previous latest release.
   - `docker buildx imagetools inspect quay.io/calico/calico:vX.Y.Z` finds the
     image.
   - This shows an open PR that sets the branch to `vX.Y.Z+1`:

     ```sh
     gh pr list -R projectcalico/calico --head bump-release-vX.Y-vX.Y.Z+1
     ```

   **If it fails:** fix the cause and run the job again on the same commit.
   Publish is safe to repeat: it skips what is already published.

### 3. Merge the open PRs

1. **Run (Manual):** if you released from `build-vX.Y.Z`, merge the release notes
   PR with a merge commit. Don't squash or rebase it, since the `vX.Y.Z` tag is
   on its commit.

   **Check:** this prints `vX.Y.Z`.

   ```sh
   git fetch --tags origin release-vX.Y
   git tag --merged FETCH_HEAD vX.Y.Z
   ```

2. **Run (Manual):** approve the PR that sets `release-vX.Y` to `vX.Y.Z+1`. It
   merges by itself once its checks pass. Merge it soon: until then, the branch
   still holds the version that is already released.

   **Check:** this prints `vX.Y.Z+1`.

   ```sh
   git fetch origin release-vX.Y
   git show FETCH_HEAD:charts/calico/values.yaml | grep '^version:'
   ```

### After the release

1. **Run (Manual):** if the release job's `post-release-checks` step failed,
   fix the cause. Then start the post-release job on the commit tagged `vX.Y.Z`
   to check again. It fails on any other commit.

   **Check:** the post-release checks passed.
2. **Run (Manual):** start e2e tests against the released version.
3. **Run:** update the `projectcalico/api` repository to match this release.

   ```sh
   git clone git@github.com:projectcalico/api.git && cd api
   git checkout -b release-vX.Y && git push origin release-vX.Y   # vX.Y.0 only
   git checkout release-vX.Y && git pull origin release-vX.Y      # patches
   make -f Makefile.local pr CALICO_GIT_REF=vX.Y.Z
   ```

   This imports the API files from `projectcalico/calico` at `vX.Y.Z` and opens
   a PR. It needs the [GitHub CLI](https://github.com/cli/cli#installation).

   > [!NOTE]
   > If an auto-api PR for this version already exists, the command prints an
   > error but still updates that PR.

   **Check (Manual):** the PR is reviewed and merged.

### Release notes

The release commit must hold its notes, since the GitHub release links to them.
This writes them and opens a PR that adds them to `release-vX.Y`:

```sh
git checkout release-vX.Y && git pull origin release-vX.Y
make release-prep
```

It needs `GITHUB_TOKEN` set, with write access to `projectcalico/calico`. To see
the notes without a PR, run `make release-notes`, which only writes the file.
Move or delete the file before you run `make release-prep`, which writes it again.

Edit the notes as described below, and push the edits to the PR as new commits:

```sh
git fetch origin && git switch build-vX.Y.Z
git commit -m "Update vX.Y.Z release notes" \
  release-notes/vX.Y.Z-release-notes.md
git push origin build-vX.Y.Z
```

If more PRs merge into `release-vX.Y`, run `make release-prep` again. It remakes
the PR with new notes, on top of the newest `release-vX.Y`.

Once the PR has your commits, the command leaves it alone, so your edits are safe.
Add the new notes by hand instead. Merge `release-vX.Y` first, so that the branch
has every PR its notes name:

```sh
git fetch origin && git switch build-vX.Y.Z && git pull origin build-vX.Y.Z
git merge origin/release-vX.Y
make release-notes
git add --patch release-notes/vX.Y.Z-release-notes.md
git commit -m "Add new vX.Y.Z release notes"
git restore release-notes/vX.Y.Z-release-notes.md
git push origin build-vX.Y.Z
```

The PR needs a person to merge it, since you can release from its branch first.
See [Prepare the release](#1-prepare-the-release).

A merged PR's note is included only if the PR:

- is in the `Calico vX.Y.Z` milestone,
- has the `release-note-required` label, and
- has a release note in its description.

To check, list the milestone's PRs:

```sh
gh pr list -R projectcalico/calico --state merged \
  --search 'milestone:"Calico vX.Y.Z"'
```

The generated file opens with the date and two placeholder headings,
`#### Headline feature 1` and `#### Headline feature 2`. Every PR then lands
under `#### Other changes`, one line each with its link and author, and
`#### Bug fixes` is left empty. When editing:

- For a `vX.Y.0` release, replace the placeholders with one
  `#### Headline features` heading. Give each major feature a `#####` heading
  that links its PR, and a short paragraph on what it does for users.
- Say in that paragraph if the feature breaks, deprecates, or changes existing
  behaviour, or needs a step before a downgrade.
- For a patch, delete the placeholders.
- Move each bug fix from `Other changes` to `Bug fixes`. Fix wording, not
  layout.

For the expected format, see the [v3.33.0 notes
(minor)](https://github.com/projectcalico/calico/blob/release-v3.33/release-notes/v3.33.0-release-notes.md)
and the [v3.32.2 notes
(patch)](https://github.com/projectcalico/calico/blob/release-v3.32/release-notes/v3.32.2-release-notes.md).

## Hashrelease

A hashrelease is a build of one commit, named by its git hash, for testing
before a release. CI builds one on a schedule and publishes it to the
hashrelease server; that needs nothing from you. This section is for building
one yourself and pushing it to your own registries, for example to test a change
to the release code.

### What you need

- Your own image registry, with `docker login` done.
- Your own Helm chart registry, with `helm registry login` done.
- Optionally, a GitHub token in `GITHUB_TOKEN` or from `gh auth login`. The
  build reads PRs from GitHub to write release notes, and requests without a
  token are rate-limited. To skip the notes, add `--no-release-notes`.

You don't need write access to `projectcalico/calico`.

> [!WARNING]
> Use your own registries, not the Calico ones. Without `--registry`,
> `--operator-registry` and `--helm-registry`, publish pushes to the Calico
> registries.

### Flags

`--help` lists most on/off flags as `--[no-]<name>`, with a default. `--<name>`
turns one on and `--no-<name>` turns it off. Each also reads the environment
variables shown beside it. The ones a hashrelease run most often needs:

- `--images`: images are off by default for a hashrelease. Add this to build and
  publish them.
- `--no-validation`: skips checks a CI run needs, such as being on a release
  branch.
- `--no-publish-to-hashrelease-server`: the server is on by default. Add this
  unless you are publishing to it, which also needs
  `--hashrelease-server-bucket`.
- `--no-latest`: publishing to the hashrelease server marks the hashrelease as
  latest by default. Only CI may do that, so add this when you publish to the
  server yourself.
- `--no-release-notes`: skips the release notes.

### Build and publish

Commands run from `release/`, after `make build`.

> [!TIP]
> Check a command's `--help` before copying an example. It lists the flags this
> build accepts.

1. **Run:** build it. `--operator-registry` is required whenever `--registry` is
   set. See [Flags](#flags) for the others.

   ```sh
   ARCHS=amd64 ./bin/release hashrelease build --no-validation --images \
     --registry <YOUR REGISTRY> --operator-registry <YOUR REGISTRY>
   ```

   **Check:** the release images, an operator image, and `_output/hashrelease`
   exist.
2. **Run:** publish it to your own registries, without the hashrelease server or
   the image scan.

   ```sh
   ./bin/release hashrelease publish --no-validation --images \
     --registry <YOUR REGISTRY> --operator-registry <YOUR REGISTRY> \
     --helm-registry <YOUR HELM REGISTRY> \
     --no-publish-to-hashrelease-server --no-image-scan
   ```

## Dry runs with `--local`

`--local` runs local work as normal and turns every remote change into a dry run.
Reads still happen. Add it to any command to check a run before it touches
anything remote.
