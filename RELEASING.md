# Releasing AgentBus

A release is made by GitHub Actions when a `v*` tag is pushed
(`.github/workflows/release.yml`). Nothing is built or published from a laptop.

The workflow has four jobs. `tag` checks the tag. `gate` checks that CI passed on `main` for the
tag's exact commit; it runs no test again. `build`
builds everything the release publishes: the cockpit, the tools bundles, and goreleaser with
publishing skipped. It holds no secret. `publish` holds the two tokens and has no checkout. It
uploads the build's files with `gh` and runs nothing from them.

`build` runs the cockpit's `npm` install scripts, and the cockpit goes into the binary. Nothing
checks the cockpit's build beyond its own lockfile. A bad cockpit dependency would ship in the
release, though it never sees a token.

## Make a release

1. **Tag the cockpit first.** The release packs the cockpit at the tag of the same name
   (`tools/pack-cockpit.sh`), so `StaysUp/agentbus-cockpit` needs `vX.Y.Z` before this repo does.
   **Pack the registry, and tag it too.** The registry's packages are committed here, in
   `packages/dist`, with the registry commit they came from. When the registry's `main` has moved,
   run `sh tools/pack-registry.sh main` and land the change. Then tag that same registry commit:
   `StaysUp/agentbus-registry` needs `vX.Y.Z` as well. The release compares `packages/dist` with
   the registry at that tag (`tools/pack-registry.sh --check`), and a dry run compares it with the
   registry's `main`. In both, the build stops before anything is published when:
   - `packages/dist` differs from the registry, in a file or in the commit;
   - the registry lacks a tool that `packages/default-tools.txt` names;
   - the registry lacks a package that `tools/release-packages.txt` names;
   - this version's `agentbus packages check` refuses a package;
   - a package copied into `packages/testdata/registry` for the tests is not the registry's file.
     Change a package in the registry first, then copy it here.

   The build clones the public registry for this, so it needs the network. It needs no secret.
   So run a dry run of `main` before you tag the registry (step 3 uses it too).
2. **Write the notes.** Add `release-notes/vX.Y.Z.md` on `main`, reviewed like any change. It
   becomes the release body word for word. In the same change, run
   `sh tools/changelog-join.sh X.Y.Z`. It moves every file in `changes/` into `CHANGELOG.md`
   under the new version, and removes them. The tag check refuses a tag whose `CHANGELOG.md`
   lacks the version or whose `changes/` still holds a change file.
3. **Run the live check.** AGENTS.md asks for one before every release: a real runner on another
   machine, connected to control on this one, running a turn. `--remote-runner` does it with the
   Lima VM `agentbus-dev` as the other machine. It installs the build of a dry run of `main`
   (see Dry run below), so nothing is built on a laptop. Download the run's `release` artifact,
   and set `AGENTBUS_VERSION` to the version its tarballs name (`agentbus_VERSION_linux_arm64.tar.gz`).
   Not beside a gate on this machine:
   ```sh
   gh run download RUN_ID -R staysup/agentbus -n release -D /tmp/agentbus-dry
   AGENTBUS_RELEASE_URL=file:///tmp/agentbus-dry AGENTBUS_VERSION=VERSION sh tools/launch-check.sh --remote-runner
   ```
4. **Push `main`, then tag it and push the tag.** The tag must be on `main`, and a plain
   `vX.Y.Z`. The workflow refuses a prerelease such as `v0.7.0-rc.1`, because the newest release
   is what install.sh and Homebrew take.
   ```sh
   git push origin main
   git tag -a vX.Y.Z -m vX.Y.Z
   git push origin vX.Y.Z
   ```
5. **Watch the run.** `gh run watch -R staysup/agentbus` or the Actions tab. It stops at once if
   the tag is not a release version, is not on `main`, has no notes file, or its changelog was
   not joined. Tag a commit whose CI
   run on `main` has already passed, or the gate stops. Then the gate and
   the build run side by side. When both pass, `publish` waits for you: approve the `release`
   deployment, and it publishes the GitHub release, then the Homebrew formula.
6. **Check the release.** The release page lists four tarballs, `checksums.txt` and the tool
   sources. Add a demo video by hand if there is one (`gh release upload vX.Y.Z FILE`). Then check
   both install paths:
   ```sh
   AGENTBUS_VERSION=X.Y.Z sh tools/launch-check.sh --remote-runner
   AGENTBUS_VERSION=X.Y.Z sh tools/launch-check.sh --brew
   ```
   `--remote-runner` also joins the VM to the check's control and runs a turn there, with the
   release installed in the VM too. It starts the VM only if it is stopped, and then stops it.

The notes live in a file, not in the tag's message, because a file is reviewed with the code,
and git drops tag-message lines that start with `#`, which Markdown headings need.

## Dry run

Actions → Release → Run workflow, on any branch. `build` makes a snapshot named after the last
tag, published or not, with the cockpit's `main` and the registry's `main`, checks the registry's packages as a
release does, and gathers what a release would publish. The files are kept as the
run's `release` artifact for 7 days. Nothing is published and no secret is read.

## One-time setup: the Homebrew tap token

The `publish` job puts the formula in `staysup/homebrew-tap` with a token of its own. The
workflow's own `GITHUB_TOKEN` cannot write to another repository.

A tag push runs `release.yml` as it is at the tagged commit, so whoever can push a `v*` tag can
change what runs beside the token. Do steps 1 and 2 **before** the secret exists.

1. **Lock the tags.** `StaysUp/agentbus` → Settings → Rules → Rulesets → New ruleset → New tag
   ruleset. Name `release tags`, Enforcement status Active, Target tags → Add target → Include by
   pattern `v*`. Tick Restrict creations, Restrict updates and Restrict deletions. In the Bypass
   list, add yourself if it offers your account. If it offers only roles, add Repository admin
   and check that you are the only admin. Save.

   Make the same ruleset on `StaysUp/agentbus-cockpit`. The build packs the cockpit at its tag
   and runs the cockpit's npm scripts before goreleaser, so a moved cockpit tag would change
   what the release publishes.
2. **Create the environment.** Settings → Environments → New environment → `release`.
   - Deployment branches and tags → Selected branches and tags → Add deployment branch or tag
     rule → Ref type: Tag, pattern `v*`.
   - Required reviewers: tick it and add yourself. Each release then waits for your approval
     before `publish` gets the tokens. Leave "Prevent self-review" off, since you approve your
     own releases.
   - Untick "Allow administrators to bypass configured protection rules".
3. **Create the token.** GitHub → Settings → Developer settings → Personal access tokens →
   Fine-grained tokens → Generate new token.
   - Name: `agentbus homebrew-tap release`
   - Resource owner: `StaysUp`
   - Expiration: 90 days. Put the date in your calendar.
   - Repository access: Only select repositories → `StaysUp/homebrew-tap`
   - Repository permissions: Contents → Read and write. Nothing else (Metadata: read is added on
     its own).
   - If the organisation requires approval for fine-grained tokens, approve it under
     StaysUp → Settings → Personal access tokens → Pending requests.
4. **Add the secret.** In the `release` environment: Environment secrets → Add secret →
   name `HOMEBREW_TAP_GITHUB_TOKEN`, value the token. Do not store it anywhere else.
5. **Retire the old tokens.** Once the first release from Actions has worked, revoke the two
   tokens kept in your keychain for releases from the laptop, and remove them from the keychain.

To renew, generate a new token the same way and replace the secret's value.

## When a run stops

**Before `publish`** (the tag check, the gate or the build failed): nothing is out. If the gate
stopped because `main`'s CI had not passed yet, wait for it and re-run the gate. If that CI run was
cancelled by a newer push, re-run it on `main` first, wait for it to pass, then re-run the gate. A
test that fails is a bug to fix on `main`, never something to re-run until it passes. If the tag
itself is wrong, do not move or reuse it: Go's module proxy may already hold it. Fix `main` and
release the next patch version. If a fault is found before you approve `publish`, cancel the run
and do the same. v0.7.2 is such a tag: tagged and built, never published, its work ships in
0.7.3.

**In `publish`:** it checks the build's files, creates the GitHub release, then writes the
formula. Find the run's id with `gh run list -R staysup/agentbus --workflow release.yml`. A
re-run of `publish` waits for your approval of the `release` deployment again.

- **It failed before the formula step.** Check whether the release got out:
  ```sh
  gh release view vX.Y.Z -R staysup/agentbus --json isDraft
  ```
  - No release found: re-run the failed jobs.
    `gh run rerun RUN_ID -R staysup/agentbus --failed`
  - `"isDraft": true`: nothing is out. Delete the draft, then re-run, in one line:
    `gh release delete vX.Y.Z -R staysup/agentbus --yes && gh run rerun RUN_ID -R staysup/agentbus --failed`
  - `"isDraft": false`: the release is out. Go on as for the formula step below.

  A failed check of the files will fail again on a re-run: re-run all jobs instead
  (`gh run rerun RUN_ID -R staysup/agentbus`), which builds the tag again. So does a re-run
  after the build's files are gone (7 days).
- **Only the formula step failed** (an expired token, say). The release is out and `brew` still
  installs the old version. Do not delete the release and do not re-run the job. From the
  framework checkout, put the formula in with your own sign-in:
  ```sh
  sh tools/release-formula.sh vX.Y.Z RUN_ID
  ```
  It writes nothing unless the run's files download, the formula names X.Y.Z, and vX.Y.Z is the
  latest release. Then check it: `AGENTBUS_VERSION=X.Y.Z sh tools/launch-check.sh --brew`.
  Renew the token before the next release.
  After 7 days the run's files are gone, and a new build of the tag would not match the sums
  already published. Leave Homebrew where it is and make the next patch release.

Never approve or re-run the `publish` of an older tag once a newer version is out. It would
make the older release Latest, which install.sh takes.

## Later: a signed Homebrew cask

goreleaser has deprecated `brews` (formulas) for `homebrew_casks`. We keep `brews` for now:
`goreleaser check` warns about it, and `brew install staysup/tap/agentbus` keeps working.

A cask does not fit yet. Homebrew marks a cask's download as quarantined, and macOS then refuses
to run a binary that is not signed with a Developer ID and notarized. Today the `agentbus` binary
is unsigned. The bundled Node.js is already signed by its publisher. goreleaser's docs offer a post-install hook that
removes the quarantine mark instead; that skips Apple's check for everyone who installs, and
Apple may stop it working, so we do not use it.

What a signed cask needs:

1. **Apple Developer Program** membership for the organisation ($99 a year).
2. **A "Developer ID Application" certificate**, exported from Keychain as a `.p12` with a
   password.
3. **An App Store Connect API key** (Users and Access → Integrations → Team Keys), role
   Developer: a `.p8` file, its key ID and the issuer ID.
4. **Five secrets in the `release` environment:** `MACOS_SIGN_P12` (the `.p12`, base64),
   `MACOS_SIGN_PASSWORD`, `MACOS_NOTARY_KEY` (the `.p8`, base64), `MACOS_NOTARY_KEY_ID`,
   `MACOS_NOTARY_ISSUER_ID`.
5. **Code work, ours:**
   - A `notarize.macos` block in `.goreleaser.yaml`, enabled when `MACOS_SIGN_P12` is set. It
     signs and notarizes the darwin `agentbus` binaries, and runs on the Linux runner.
   - Then swap `brews` for `homebrew_casks` (same tap, `directory: Casks`, and `conflicts` with
     the old formula), and add a note that moves formula users over.
