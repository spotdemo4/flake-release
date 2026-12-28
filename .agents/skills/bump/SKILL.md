---
name: bump
description: Releases a new version with bumper, then follows the release through CI on every forge until it is published, rerunning or fixing what fails. Use when asked to bump the version or cut, publish or check a release, optionally with a bump type (patch, minor or major) or the packages to release.
argument-hint: "[patch|minor|major] [package...]"
---

# Bump

[bumper](https://trev.zip/llc/bumper) works out each package's next version from the [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) since its last tag: `feat` is minor, `fix` is patch, a `!` or `BREAKING CHANGE` footer is major, and the `ci` and `docs` scopes and other types don't release. It writes the version to the project's files, commits them as `bump: ...` and tags the commit, `v1.2.3` for the root package or `<dir>/v1.2.3` for one in a subdirectory. Pushing a tag starts the `release` workflow, whose `flake-release` creates the release, uploads archives of its `packages.*` and `appimages.*` outputs, pushes container images of its `images.*` outputs and, with `PACKAGE_REGISTRY_TOKEN` set, publishes the package to the forge's package registry. The `bump` workflow does this on a schedule. This skill does it now, and makes sure every part of the release was published.

## Find the forges

The release workflow runs on each forge that hosts the project:

- Forgejo, as [llc/flake-release](https://trev.zip/llc/flake-release) on trev.zip, which is `origin`.
- GitHub, as [spotdemo4/flake-release](https://github.com/spotdemo4/flake-release), which mirrors `origin`.

On each forge, `workflows/release.yaml` in its directory (`.forgejo` or `.github`) says which tags release (`on.push.tags`) and what each job publishes (`PACKAGES`).

Use each forge's MCP tools or CLI (`gh`, `fj`) when they're available, or else its REST API with `curl` (`https://api.github.com` or `https://trev.zip/api/v1`).

## Before bumping

1. Run `git fetch --tags origin`, check that the working tree is clean and on `main`, and pull with `git pull --ff-only`. Stop and tell the user if it isn't clean, isn't on `main` or can't fast-forward.
2. Check that the `check` workflow passed for `HEAD` on `origin`'s forge, waiting for it if it's still running. Don't release a commit whose check failed; tell the user instead.
3. Check that no `bump` or `release` run is queued or running on any forge, since they share the `release` concurrency group. Wait for them to finish, then pull again, as a scheduled bump may have just released.
4. Check that the previous release succeeded on every forge. A new release won't repair it, so tell the user about one that didn't.

## Bump

1. Run bumper from the `bump` dev shell without pushing, so the bump can be checked before anything is published:

   ```sh
   nix develop .#bump -c bumper --no-push
   ```

   It prints the release plan, then commits and tags the bump locally. Add flags for what the user asked for:
   - A bump type: `--bump-type <type>`, which replaces the type the commits imply for each package that releases.
   - Packages to release, or a release without releasing commits: `--force-package <dir>` for each package (`.` is the root) or `--force` for every package, with `--force-bump-type <type>` for more than a patch. bumper always releases the packages that have releasing commits too.

2. If nothing releases, bumper changes nothing. Tell the user which commits it skipped and ask whether to force a release, as the `bump` workflow's manual run does by default.
3. Read the plan, `git show --stat HEAD` and `git tag --points-at HEAD`. If they hold a major bump or a package the user didn't ask for, or change files that shouldn't hold the version, ask the user before going on. bumper's commit is the same release commit the `bump` workflow makes, so leave its message as it is.
4. Run `nix flake check`. The release builds the bumped version, so a failure here would fail it too.
5. Push the bump commit and its tags together, with `git push --atomic origin main <tag>...`. Then check that the tags reached GitHub with `git ls-remote --tags https://github.com/spotdemo4/flake-release`, and tell the user if they haven't a few minutes later. Never force push.

To drop a bump that hasn't been pushed, such as when the check fails or the push is rejected because `main` moved, delete its tags with `git tag -d <tag>...` and run `git reset --hard @{u}`. The tree was clean, so this only drops bumper's commit. Fix the cause in its own commit if there is one, and start again from the beginning.

## Follow the release

Releases can take a while to build, especially cross-compiled packages, so check every few minutes rather than continuously until every run has finished. For each forge, and each new tag that matches its release workflow's tags:

1. The `release` run for the tag succeeded, including GitHub's `check` job, which tests the action. Jobs whose `if` doesn't match the tag are skipped, as they should be. A run cancelled while it was queued, as when several tags are pushed at once and the `release` concurrency group replaces the queued run, released nothing.
2. The `check` run for the bump commit on `main` succeeded.
3. The release for the tag exists, isn't a draft or prerelease, and its changelog lists the commits since the previous tag of its package.
4. The release job's log has no warnings about skipped packages. flake-release skips a package with no version, or no tag for its version, with only a warning, and the run still succeeds when anything else released.
5. The release has an asset for each `packages.*` and `appimages.*` entry in the job's `PACKAGES`, named with the new version. Compare them with the previous release of the same package, which still has its assets (flake-release keeps the assets of the latest two). The names should match apart from the version, and the sizes should be similar. A job without `PACKAGES` makes a release with only the changelog.
6. For `images.*` entries, the release's `## Packages` section lists the image at the new version, and the registry has it, with a platform for each entry. Check it with `nix run nixpkgs#skopeo -- inspect --raw docker://<image>:<version>`, or the forge's packages API for a private image.
7. With `PACKAGE_REGISTRY_TOKEN` set, the `## Packages` section lists the package at the new version, and its link opens.

## Fix what failed

Read the failed job's log and find the cause:

- **Transient**, such as a network, registry or runner error, or a timeout: rerun the failed jobs, with `gh run rerun <run-id> --failed` on GitHub, or `POST /api/v1/repos/<owner>/<repo>/actions/runs/<run-id>/rerun` on Forgejo 17 and later, where `<run-id>` is the run's ID rather than the run number in its URL. Where neither works, ask the user to rerun it from the web UI. Rerunning is safe: flake-release updates the existing release and skips what registries already have.
- **In the project**, such as a failed build, a wrong version or a bug in flake-release, which releases itself with the version being released: don't move, delete or recreate a pushed tag, release or package. Explain the cause to the user, and with their go-ahead, fix it on `main` in a `fix` commit and release it as a new patch with this skill.
- **In the forge's setup**, such as a missing secret, a token without permission or a disabled package registry: tell the user what to change, which can't be done from the repository, then rerun the release once they have.

Check the release again after each rerun.

## Finish

Summarize the versions and tags released and the bump commit. For each forge, give the release link, and the assets, images and packages it published. Note anything that was rerun or fixed, and anything still wrong.
