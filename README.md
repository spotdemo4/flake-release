# <img src="https://brand.nixos.org/internals/nixos-logomark-default-gradient-none.svg" alt="NixOS" width="24"> flake release

[![check](https://trev.zip/llc/flake-release/actions/workflows/check.yaml/badge.svg?branch=main&logo=forgejo&logoColor=%23bac2de&label=check&labelColor=%23313244)](https://trev.zip/llc/flake-release/actions?workflow=check.yaml)
[![vulnerable](https://trev.zip/llc/flake-release/actions/workflows/vulnerable.yaml/badge.svg?branch=main&logo=forgejo&logoColor=%23bac2de&label=vulnerable&labelColor=%23313244)](https://trev.zip/llc/flake-release/actions?workflow=vulnerable.yaml)
[![nixpkgs](https://nix-shield.trev.zip/?url=https://trev.zip/llc/flake-release/raw/branch/main/flake.lock&input=nixpkgs&logoColor=%23bac2de&labelColor=%23313244&color=%235277C3)](https://nixos.org/)
[![go](<https://shields.trev.zip/badge/dynamic/regex?url=https://trev.zip/llc/flake-release/raw/branch/main/go.mod&search=toolchain%20go(.*)&replace=%241&logo=go&logoColor=%23bac2de&label=version&labelColor=%23313244&color=%2300ADD8>)](https://go.dev/doc/devel/release)

Generates release artifacts for packages in a nix flake:

- `dockerTools.buildLayeredImage` & `dockerTools.streamLayeredImage` can be uploaded to a container registry
- packages have every non-empty output bundled into a `.tar.xz`, or a `.zip` on Windows
- archives contain a single top-level folder named after the asset, such as `app_1.2.3_linux_amd64/`
- `out` contents are placed in that folder, while other split outputs keep their names, such as `bin/`, `dev/`, and `doc/`
- symlinks that point within their output are kept, while those pointing elsewhere, such as other nix store paths, are replaced with copies of their targets; Windows `.zip` archives never contain symlinks
- dynamic ELF executables in the `out` and `bin` outputs are patched with their non-glibc dependencies
- shell scripts in the `out` and `bin` outputs are patched to find bundled files relative to themselves and other nix store programs through `PATH`
- Linux packages whose `meta.mainProgram` is a script rather than a native binary can be bundled into an AppImage when explicitly enabled
- packages whose outputs contain only an `.AppImage`, `.apk`, `.aab`, or already compressed archive upload that file as is; Android packages are named without a platform, such as `app_1.2.3.apk`, since they don't run on the system that built them, and APKs without a signature, which Android won't install, are [signed](#apk-signing) when a keystore is set and named `app_1.2.3_unsigned.apk` otherwise
- Go, Cargo, npm, PyPI, Maven, Gradle, rebar3, Gleam, Swift, and NuGet packages can be published from package source manifests, to the git host's package registry and to crates.io, npmjs.com, pypi.org, Maven Central, pkg.go.dev, hex.pm, and nuget.org

Packages are built and published in order of their platform's distance from the runner, so a slow cross-compiled build doesn't hold up the rest of the release: native packages and container images first, then [package registries](#package-publishing), then packages for another architecture on the same OS, another OS, and finally another OS and architecture. Container image destinations are validated before anything is built, and the combined image manifest is updated once every image is uploaded.

Runs that produce no releasable outputs fail without creating a release, unless an [unscoped CI tag](#release-tags) tags none of the selected packages, which succeeds without releasing anything, or no packages were selected and the flake provides no packages for the current system; then a release is created with only the changelog. Works with GitHub, Gitea & Forgejo

### Release description

The release description starts with a changelog of the commit subjects since the previous release, grouped into features, fixes, and other changes.

A host links a `#123` reference to its own issue or pull request, so on a mirror or fork, references to pull requests merged upstream would point at an unrelated issue, or nowhere. A reference is rewritten as a link to the upstream pull request, such as `[owner/repo#123](https://host/owner/repo/pulls/123)`, when that pull request was merged as the commit itself. The upstream repository is `GIT_UPSTREAM_URL`, or otherwise every one of the release repository's fork parent, the repository it pull mirrors on Forgejo and Gitea, and its homepage or website that is a repository on a GitHub, Gitea, or Forgejo host, such as a GitHub push mirror whose homepage is the Forgejo repository it mirrors. Other references, such as to the release repository's own issues, are kept as they are, and so are references to commits other than the last of a rebase-merged pull request, since a pull request records only one merge commit.

Finding the upstream takes one API request for the release repository and one for each candidate repository, and only once an upstream is found does each reference take one more request per upstream. Requests to the release host use `GIT_TOKEN`, requests to github.com use `GITHUB_TOKEN`, and requests to any other host are unauthenticated. A host that fails a lookup, such as by rate limiting it, is warned about once and not asked again during the run, and references that only it could link are kept as they are.

Once everything is published, a `## Packages` section is added to the release description, listing the combined container image and each package published to a registry, with a link to its page:

- Container images in the git host's default registry link to the image's page on the host: on GitHub, `https://github.com/{owner}/{repo}/pkgs/container/{name}`, and on Forgejo and Gitea, `{server}/{owner}/-/packages/container/{name}/{version}`. Images in any other registry are listed without a link.
- On Forgejo and Gitea, packages link to `{PACKAGE_REGISTRY_URL}/{owner}/-/packages/{type}/{name}/{version}`.
- On github.com, npm, Maven, and NuGet packages link to `https://github.com/{owner}/{repo}/pkgs/{type}/{name}`, which is the page for packages linked to the repository they are published from. They are listed without a link when `PACKAGE_REGISTRY_OWNER` or `PACKAGE_REGISTRY_URL` points elsewhere.
- Packages published to [public registries](#public-registries) link to their version's page, such as `https://crates.io/crates/{name}/{version}`.
- A Gradle build may publish only its subprojects, so Gradle packages are listed by group as `group:*:version`. They link to the group's packages on Forgejo, Gitea, and Maven Central, and are listed without a link on GitHub.

Lines already in the section are kept, so runners that release different packages to the same release each add their own. Packages published before a failure are still listed, while images are listed only once their combined manifest is updated. The release has already been published by then, so a failure to update the description only logs a warning. Dry runs log the links instead of updating the release.

## Usage

```sh
flake-release [packages...] [--dry-run] [--bundle-appimage]
flake-release --build [packages...]
flake-release --version
```

Packages are flake attribute paths such as `packages.x86_64-linux.server`. If a package isn't found, the current system is inserted after its first attribute, so `packages.server.x86_64-unknown-linux-musl` resolves to `packages.x86_64-linux.server.x86_64-unknown-linux-musl` on `x86_64-linux`.

### Package groups

An attribute that is a set of packages selects every package in it, and in the sets in it. A flake can therefore say what it releases, instead of a workflow listing it:

```nix
releases.x86_64-linux = with self.packages.x86_64-linux; {
  server = {
    inherit server;
    windows = server.x86_64-w64-mingw32;
  };
  cli = { inherit cli cli-npm; };
};
```

`flake-release releases.server` releases both packages of `server`, `releases.x86_64-linux.server.server` and `releases.x86_64-linux.server.windows`, and `flake-release releases.x86_64-linux` releases every group. Packages are released in the order of their names, except that one is released after those it [depends on](#multiple-releases). When a package in a group can't be evaluated, none of the group is released, while other selected packages still are, and the run [fails](#multiple-releases).

### Building without releasing

`flake-release --build [packages...]` builds what a release of the packages builds with Nix, which is every output and the `src` that package registries get, without publishing anything. It needs neither a tag nor a token, so a workflow can run it before it tags a version, when a package that doesn't build can still be fixed. When a package fails to build, the others are still built, and the run fails. A package that can't be evaluated fails the run before anything is built. It doesn't run the [registry dry runs](#multiple-releases) that `--dry-run` does, nor bundle AppImages, which `--bundle-appimage` only does in a release.

### Release plan

Before publishing anything, flake-release prints a plan of what it releases and where. When run in a terminal, it then asks for confirmation, and any answer but `y` or `yes` aborts:

```text
Release plan
v1.2.3 to https://trev.zip/llc/app
|-- packages.x86_64-linux.default (linux/amd64)
|   |-- release artifact
|   |-- cargo package app@1.2.3 to crates.io (already published)
|   `-- cargo package to Forgejo at https://trev.zip/api/packages/llc/cargo/ (missing PACKAGE_REGISTRY_TOKEN)
`-- images.x86_64-linux.default (linux/amd64)
    `-- container image to trev.zip/llc/app:1.2.3

Would you like to proceed? [y/N]
```

- Packages and container images that their registry already has are marked `already published`, or `partly published` when it has only some of a version's PyPI distributions or Gradle publications, and [aren't published again](#tools-and-versions). The plan says so when a registry can't be asked, such as with a wrong token. Each registry is asked again just before a release publishes. The plan doesn't look up the release or its artifacts, which are also skipped when they exist, nor packages in registries that aren't enabled.
- Lines in red can't be released, usually until the [environment variables](#environment) they name are set. They include every package manifest found in the selected sources that could be published to a [registry](#package-publishing) that isn't enabled, unless the manifest opts out of publishing. Releases that [already failed](#multiple-releases), and those skipped because they depend on one, are in red too. Everything else is still released, except that nothing can be released without `GIT_TOKEN`, so the run fails after printing the plan.
- Dry runs, CI jobs, which are detected by the `CI` variable or an Actions environment, and runs whose standard input isn't a terminal print the plan and continue without asking. When only standard error is redirected, as in `flake-release 2>log`, the question couldn't be seen, so the run fails before doing anything. Redirect standard input too, as in `flake-release 2>log </dev/null`, to release without asking.

### Environment

| Variable                          | Description                                                                          | Default                                                     | Example                        |
| --------------------------------- | ------------------------------------------------------------------------------------ | ----------------------------------------------------------- | ------------------------------ |
| PACKAGES                          | Packages to release, separated by spaces or newlines; added to any arguments         | all packages for the current system                         | `default api`                  |
| GIT_TYPE                          | Host type for release                                                                | detected from the CI environment or origin URL              | `github` / `gitea` / `forgejo` |
| GIT_REPOSITORY                    | Repository to push releases                                                          | `GITHUB_REPOSITORY` in Actions, or from `remote.origin.url` | `spotdemo4/flake-release`      |
| GIT_SERVER_URL                    | Server to push releases                                                              | `GITHUB_SERVER_URL` in Actions, or from `remote.origin.url` | `https://github.com`           |
| GIT_ACTOR                         | User for Gitea & Forgejo                                                             | `GITHUB_ACTOR` in Actions, or Git user name                 | `github-actions[bot]`          |
| GIT_TOKEN                         | Token used to push releases                                                          | `GITHUB_TOKEN`                                              |                                |
| GIT_UPSTREAM_URL                  | Repository that changelog `#123` references [link to](#release-description)          | fork parent, pull mirror source, or homepage                | `https://trev.zip/llc/repo`    |
| GITHUB_TOKEN                      | github.com access token for Nix, and release token when `GIT_TOKEN` is unset         |                                                             |                                |
| TAG                               | Release only packages with this version; see [release tags](#release-tags)           | CI tag event                                                | `packages/api/v1.2.3`          |
| CONTAINER_REGISTRY                | Container registry                                                                   | `ghcr.io` on GitHub, `GIT_SERVER_URL` host                  | `ghcr.io`                      |
| CONTAINER_REGISTRY_USERNAME       | Username for container registry                                                      | `GIT_ACTOR`                                                 | `github-actions[bot]`          |
| CONTAINER_REGISTRY_PASSWORD       | Password for container registry                                                      | `GIT_TOKEN`                                                 |                                |
| PACKAGE_REGISTRY_OWNER            | Package owner or namespace                                                           | owner from `GIT_REPOSITORY`                                 | `spotdemo4`                    |
| PACKAGE_REGISTRY_URL              | Registry URL override                                                                | [host-specific](#package-publishing)                        | `https://npm.pkg.github.com`   |
| PACKAGE_REGISTRY_USERNAME         | Registry username                                                                    | `GIT_ACTOR`                                                 | `github-actions[bot]`          |
| PACKAGE_REGISTRY_TOKEN            | Package registry write token; enables package publishing                             |                                                             |                                |
| CRATES_IO_TOKEN                   | crates.io API token; enables [publishing](#public-registries) to crates.io           |                                                             |                                |
| NPMJS_TOKEN                       | npmjs.com access token; enables [publishing](#npmjscom) to npmjs.com                 |                                                             |                                |
| NPMJS_TRUSTED_PUBLISHING          | Publish to npmjs.com with [trusted publishing](#trusted-publishing) instead          | `false`                                                     | `true`                         |
| PYPI_TOKEN                        | pypi.org API token; enables publishing to pypi.org                                   |                                                             |                                |
| PYPI_TRUSTED_PUBLISHING           | Publish to pypi.org with [trusted publishing](#trusted-publishing) instead           | `false`                                                     | `true`                         |
| MAVEN_CENTRAL_USERNAME            | Maven Central Portal user token username                                             |                                                             |                                |
| MAVEN_CENTRAL_TOKEN               | Maven Central Portal user token password; enables publishing to Maven Central        |                                                             |                                |
| MAVEN_CENTRAL_SIGNING_KEY         | ASCII-armored PGP private key that signs Maven Central bundles                       |                                                             |                                |
| MAVEN_CENTRAL_SIGNING_PASSWORD    | Passphrase for `MAVEN_CENTRAL_SIGNING_KEY`, when it is encrypted                     |                                                             |                                |
| PKG_GO_DEV_PUBLISHING             | Enables [publishing](#public-registries) Go modules to pkg.go.dev                    | `false`                                                     | `true`                         |
| HEXPM_TOKEN                       | hex.pm API key; enables publishing to hex.pm                                         |                                                             |                                |
| HEXPM_STAGED_TIMEOUT              | How long to wait for approval of a [staged release](#staged-releases) on hex.pm      | don't wait                                                  | `30m`                          |
| NUGET_TOKEN                       | nuget.org API key; enables publishing to nuget.org                                   |                                                             |                                |
| NUGET_TRUSTED_PUBLISHING          | Publish to nuget.org with [trusted publishing](#trusted-publishing) instead          | `false`                                                     | `true`                         |
| NUGET_USERNAME                    | nuget.org user who created the trusted publishing policy; required with it           |                                                             | `spotdemo4`                    |
| ANDROID_SIGNING_KEYSTORE          | Base64-encoded JKS or PKCS#12 keystore; enables [APK signing](#apk-signing)          |                                                             |                                |
| ANDROID_SIGNING_KEYSTORE_PASSWORD | Password for `ANDROID_SIGNING_KEYSTORE`                                              |                                                             |                                |
| ANDROID_SIGNING_KEY_ALIAS         | Alias of the signing key; required when the keystore holds several keys              | the keystore's only key                                     | `release`                      |
| ANDROID_SIGNING_KEY_PASSWORD      | Password for the signing key                                                         | `ANDROID_SIGNING_KEYSTORE_PASSWORD`                         |                                |
| DRY_RUN                           | Validate and prepare releases without publishing or cleanup                          | `false`                                                     | `true`                         |
| DELETE_OLD_RELEASE_ARTIFACTS      | Cleanup release assets and image tags: `false`, `true`, or a release retention count | `false`                                                     | `2`                            |
| BUNDLE_APPIMAGE                   | Bundle eligible Linux script packages as AppImages                                   | `false`                                                     | `true`                         |

`GITHUB_REPOSITORY`, `GITHUB_SERVER_URL`, and `GITHUB_ACTOR` are read only as fallbacks, since GitHub, Gitea, and Forgejo Actions runners set them; setting them by hand outside Actions is deprecated. `GITHUB_TOKEN` is always passed to Nix as the `github.com` access token, so on GitHub it can serve as both; on Gitea and Forgejo set the release token as `GIT_TOKEN` and use `GITHUB_TOKEN` only for a real GitHub token.

By default, packages are released as normal output archives. Enable automatic AppImage conversion with `--bundle-appimage`, `BUNDLE_APPIMAGE=true`, or the Action input below. Explicitly selected package outputs that already contain an `.AppImage` are uploaded as AppImages regardless of this setting.

### APK signing

Android only installs signed APKs, and signing keys don't belong in the Nix store, so a package that builds an APK usually builds it unsigned. Set `ANDROID_SIGNING_KEYSTORE` to a base64-encoded keystore, such as the output of `base64 -w0 release.jks`, and `ANDROID_SIGNING_KEYSTORE_PASSWORD` to its password, and flake-release signs each unsigned APK it releases with [apksigner](https://developer.android.com/tools/apksigner), then verifies the signature before uploading it. apksigner is used from `PATH`, or built from nixpkgs like the [package tools](#tools-and-versions).

- apksigner picks the signature schemes from the APK's minimum SDK version, and aligns its files, so the APK needn't be aligned with `zipalign` first. v4 signatures, which are written to a separate `.idsig` file that only `adb` uses, are disabled.
- APKs that are already signed are released as they are, since signing them with another key would change the app's identity, and Android refuses an update signed with a different key than the installed app.
- Keep the keystore safe: every update to an app must be signed with the same key, so flake-release never generates one.
- Passwords are passed to apksigner through its environment, never on its command line.
- `.aab` app bundles aren't signed, since they are signed with an upload key for an app store rather than installed.
- Dry runs sign and verify APKs too, so a wrong keystore or password fails before a real release.

Invalid keystore settings, such as a password without a keystore or a keystore that isn't valid base64, fail before anything is published.

### Artifact retention

`DELETE_OLD_RELEASE_ARTIFACTS` (or the Action input `delete_old_release_artifacts`) accepts:

- `false`, `0`, `no`, `off`, or unset: disable cleanup (the default).
- `true`, `1`, `yes`, or `on`: keep the current release's artifacts and clean up previous artifacts.
- A positive integer `N`: keep the current release plus the newest `N-1` older releases in the same tag namespace, ordered by version.

Values are case-insensitive. Invalid values, negative counts, and fractional counts fail before publication.

For example, `DELETE_OLD_RELEASE_ARTIFACTS=2` when publishing `v1.3.0` keeps the artifacts of `v1.3.0` and `v1.2.0` and deletes those of `v1.1.0` and older. The count is per release, not per file, and includes releases without attachments since they may still have container images. Retained releases keep all attachments and container tags, the `latest` image tag is never deleted, and legacy tags with an empty version (`v`) don't count toward retention.

Cleanup runs only after the current release is published successfully, and never during dry runs. It deletes release attachments and old container tags, but not release records or package registry versions. Releases in other namespaces, or with versions equal to or newer than the current release, are left untouched. When a selected package can't be evaluated or its tag can't be resolved, nothing is cleaned up in that run, since the release it belongs to is missing its artifacts.

### Release tags

Each package's Nix `version`, or `imageTag` for a container image, is the source of truth for its release. flake-release finds the Git tag on `HEAD` or its ancestors whose version matches, with or without a leading `v` and with any namespace, and creates or updates the release for that tag. Packages are grouped by tag, so one run can release several packages of a monorepo to their own tags.

When several tags match a version, such as `packages/api/v1.0.0` and `packages/web/v1.0.0`, the tag whose namespace is the package's source directory is chosen: the `sourceRoot` directory within its `src`, or the nearest directory above it that has a tag. This is the package's path in the repository when `src` is the repository, or a `lib.fileset.toSource` rooted there. Failing that, the tag whose namespace ends in the package's `pname` is chosen, and otherwise the package fails until `TAG` selects one. A package with no version, or with no tag for its version, is skipped with a warning, and a run with nothing left to release fails, except as described below for an unscoped CI tag.

A package can name its tag namespace with `meta.releaseNamespace`, such as `"server"` or `"packages/api"`. Its tag is then `server/v1.2.3`, with or without the `v`, for its `version` or its `imageTag`, and only tags in exactly that namespace are considered, ahead of its source directory and `pname`, whether or not a tag is given as described below. This helps when flake-release can't find the package's source directory, as for `src = ./.` in a subdirectory's `default.nix`, a `lib.fileset.toSource` rooted there, or a container image, which has no `src`. Images built with a helper that copies the wrapped package's `meta`, such as trevpkgs' `mkImage`, get the package's namespace too. A package can set it from its own directory, which survives renames:

```nix
meta.releaseNamespace = baseNameOf ./.; # "server"
```

The attribute only selects the tag: the namespace is still the repository path that scoped changelogs filter on, and a Go module's path must still match it, as described in [scoped release tags](#scoped-release-tags). Its value must be a string without leading, trailing, or repeated slashes, and a package with an invalid value isn't released, which fails the run. nixpkgs rejects unknown `meta` attributes when `config.checkMeta` is enabled, which it isn't by default.

`TAG`, or a scoped tag from a CI tag event, filters the packages instead: only those whose version matches it, and whose `meta.releaseNamespace`, when set, is its namespace, are released, to that tag, which need not exist yet. A monorepo workflow triggered by tag pushes can therefore select every package, and each tag releases only its own. Branch and other non-tag events give no tag, so every package is released to the tag for its version.

An unscoped tag from a CI tag event, such as `v1.2.3`, also releases only the packages whose version matches it, but each one goes to its own tag among the tags on the same commit, chosen as above, and to the CI tag when none of them is its own. A package whose version differs from the CI tag is released too when a tag on the same commit has its version and a namespace that is its source directory, or the nearest tagged directory above it, as described above, and goes to that tag. Its `pname` is not considered here, so an unrelated tag that shares its version can't select it. A package that sets `meta.releaseNamespace` is released only when a tag on the same commit has its version in that namespace, and never to the CI tag itself, even when its version matches it. A monorepo that tags every package with one version, or tags a version group and independently versioned libraries on one commit, can therefore trigger its release workflow on the unscoped tag alone, and release every package to its scoped tag in one run, with dependency ordering across all of them. Packages that weren't tagged on that commit are skipped. When that leaves none of the selected packages, as when the tag only marks a package the workflow doesn't release, the run logs the skips and succeeds without releasing anything. Packages skipped for any other reason, such as having no version, still fail a run with nothing left to release. Don't also trigger that workflow on the scoped tags, or both runs release the same packages. Set `TAG` to the CI tag to release only the packages whose version matches it, to that tag, instead.

When no packages are selected and the flake provides none for the current system, the changelog-only release uses `TAG`, the CI tag, or the latest tag on `HEAD`.

#### Multiple releases

Every release in a run is prepared before anything is published: package metadata, versions, and tag namespaces are validated, changelogs are written, and container image destinations are checked. Registry dry runs and package builds, such as `cargo publish --dry-run`, `npm ci`, and Maven Central bundles, run just before each release publishes, since they may need packages that an earlier release in the same run publishes.

Releases are published in the order their tags are resolved, except that a release follows the releases it depends on: those publishing a Cargo dependency, an npm dependency, peer dependency or optional dependency, a Go module requirement, a Gleam or rebar3 dependency, which may be a package of either, a Swift registry dependency, or a .NET package or project reference, of one of its packages. Packages in the same release are published to a registry in the same way, and otherwise in the order they are selected, but all of them are verified before the first is published. Give a package its own tag when verifying it needs another one from the registry, as `cargo publish --dry-run` does for the crates it depends on. A summary lists each release as released, failed, or skipped.

One failure doesn't stop the other releases. When a release fails, whether while it is prepared or published, the releases that depend on it are skipped, and unrelated releases are still published. A package that can't be evaluated, or whose tag is ambiguous, fails on its own in the same way, and the other packages of its tag are released without it. What a failed release would have published is read from its source, so when that can't be read, such as for a package whose `src` can't be evaluated either, a warning says that the releases that depend on it aren't skipped. The run then exits with status 1. Fix the cause and rerun it to release the rest: what is already published isn't published again. Only problems that affect every release, such as an invalid setting or a missing `GIT_TOKEN`, stop the run before anything is published.

#### Scoped release tags

Tags may include a namespace before the version, such as `packages/api/v1.2.3`. The full tag identifies the release, and changelog history and old-artifact cleanup are limited to that namespace: the changelog lists the commits since the previous tag with the same namespace.

The namespace is treated as a case-sensitive repository path: a scoped changelog only includes commits that touch that path (compared to their first parent). Unscoped tags include changes from the entire repository. For Go modules, the namespace must match the module path within the repository.

Source manifests are discovered only from the packages released to a tag, and must match that tag's version.

Container images append the namespace to the repository path and use the version as the image tag. For example, `packages/api/v1.2.3` publishes `registry/owner/repo/packages/api:1.2.3-amd64` (per architecture), `registry/owner/repo/packages/api:1.2.3` (combined manifest), and `registry/owner/repo/packages/api:latest`. Unscoped tags publish directly to `registry/owner/repo`. Container paths are lowercased, so namespaces that differ only by case share a container repository.

### Package publishing

Package publishing is enabled by setting `PACKAGE_REGISTRY_TOKEN`. Every package manifest discovered in the selected sources is then published, limited to the kinds the registry host supports:

| Registry host | Go  | Cargo | Gradle | Maven | npm | NuGet | PyPI | Swift |
| ------------- | --- | ----- | ------ | ----- | --- | ----- | ---- | ----- |
| Forgejo       | yes | yes   | yes    | yes   | yes | yes   | yes  | yes   |
| Gitea         | yes | yes   | yes    | yes   | yes | yes   | yes  | yes   |
| GitHub        | no  | no    | yes    | yes   | yes | yes   | no   | no    |

Forgejo and Gitea use `GIT_SERVER_URL` by default. GitHub npm uses `https://npm.pkg.github.com` and GitHub Maven/Gradle use `https://maven.pkg.github.com/{owner}/{repo}` by default, and GitHub NuGet uses `https://nuget.pkg.github.com/{owner}`. `PACKAGE_REGISTRY_URL` overrides these defaults. GitHub npm packages must be published under the `PACKAGE_REGISTRY_OWNER` scope, so the staged `package.json` name is rewritten to `@owner/name`, adding the scope to an unscoped name or replacing a different scope; the name itself must be lowercase.

Swift packages are published to the [Swift package registry](https://forgejo.org/docs/latest/user/packages/swift/) as `{scope}.{name}`, where the scope is `PACKAGE_REGISTRY_OWNER` and the name is the one `Package.swift` passes to `Package(name:)`, so a package can be added with `.package(id: "owner.MyLibrary", from: "1.2.3")`. SwiftPM can also use a package straight from its repository, but only when `Package.swift` is at the root of the repository and its tag is unscoped, so the registry is the only way to use a package of a monorepo by version.

- Registry scopes are up to 39 letters, digits, and hyphens, and names up to 100 letters, digits, hyphens, and underscores, so an owner name with `_` or `.` can't be a scope, and a name outside these rules fails the run. Scopes and names are case-insensitive.
- `Package.swift` is read rather than evaluated, so its name must be a string literal, as in `Package(name: "MyLibrary", ...)`, and every `Package(name:)` in it, such as in `#if` branches, must pass the same one. Comments are ignored. Dependencies on other packages in the run are read from `.package(id:)` entries the same way.
- The package's directory in its `src` is archived as it is into a zip with a single top-level directory, as `swift package archive-source` does, so it holds exactly what `src` does: for a flake's own source, the files Git tracks. A `package-metadata.json` next to `Package.swift`, which `swift package-registry publish` reads by default, is sent as the release's metadata, such as its description, author, and repository URLs.
- Forgejo drops a version's prerelease and build metadata, so that `1.2.3-rc.1` would be published as `1.2.3`, and Swift packages with such versions fail the run on Forgejo. Gitea keeps them.

.NET projects are published as [NuGet packages](https://learn.microsoft.com/en-us/nuget/what-is-nuget), which are built with `dotnet pack` in the `Release` configuration:

- The package's ID and version are the project's `PackageId` and `PackageVersion`, as MSBuild evaluates them, so they can come from a `Directory.Build.props` in the package's `src`. A project that sets no version, such as one that only gets it from `buildDotnetModule`, is packed with the release's version. That version also applies to the projects it references that set none, so a referenced project that is released with a version of its own must set it.
- A source root can have one packable project; others next to it, such as a test project, are ignored. The package depends on the packages of the projects it references with `ProjectReference`, so release those too. A release follows the releases of the packages and projects it references, including those that referenced projects reference.
- Packages that `PackageReference` needs are restored from the sources in the project's own `nuget.config`, or from nuget.org without one. List the git host's registry there, with credentials if it needs them, to use packages from it.
- A symbol package (`.snupkg`), which a project builds with `IncludeSymbols`, is pushed after its package. GitHub doesn't accept symbol packages, so they are skipped there. A symbol package that is refused only warns, since its package is already published.
- A .NET tool with a package for each runtime is published with all of them, its own package last.
- GitHub links a package to the repository in the project's `RepositoryUrl`, so set it to the repository's URL.

On Forgejo and Gitea, each package is linked to `GIT_REPOSITORY` once it is published, so that it is listed on the repository's Packages tab. A version that is [already published](#tools-and-versions) is linked too, so rerunning a release links the packages of an earlier one.

- A package that is already linked keeps its link, even to another repository.
- The user of `PACKAGE_REGISTRY_TOKEN` needs write access to the repository's packages. Failing to link a package only warns, since it is already published.
- A package can only be linked to a repository with the same owner on the same server, so nothing is linked when `PACKAGE_REGISTRY_OWNER` or `PACKAGE_REGISTRY_URL` points elsewhere.
- Every publication of a Gradle build is linked, but of a Maven project only its root `pom.xml` coordinates, and not the modules it lists.
- Container images aren't linked by flake-release. Forgejo links them itself, by their `org.opencontainers.image.source` label or their name.

Packages can also be published to [public registries](#public-registries), independently of the git host's registry.

`PACKAGE_REGISTRY_TOKEN` never falls back to `GIT_TOKEN`, so publishing stays opt-in. On GitHub, the workflow's `GITHUB_TOKEN` can be passed as `PACKAGE_REGISTRY_TOKEN` when the job has `packages: write` and publishes to packages owned by or linked to the workflow's repository; publishing to another owner or repository requires a personal access token (classic) with `write:packages`. Forgejo and Gitea Actions tokens can't write packages, so they need a dedicated token with package write access. `PACKAGE_REGISTRY_USERNAME` defaults to `GIT_ACTOR`; Forgejo and Gitea require it for PyPI Basic authentication. Container registry credentials remain separate under `CONTAINER_REGISTRY_USERNAME` and `CONTAINER_REGISTRY_PASSWORD`.

#### Public registries

Each public registry is enabled by its own token, [trusted publishing](#trusted-publishing), or for pkg.go.dev, which needs no credentials, a flag, works with any git host, and is published to alongside the git host's registry when `PACKAGE_REGISTRY_TOKEN` is also set:

| Registry      | Packages      | Enabled by                                  | Also requires                                         |
| ------------- | ------------- | ------------------------------------------- | ----------------------------------------------------- |
| crates.io     | Cargo         | `CRATES_IO_TOKEN`                           |                                                       |
| npmjs.com     | npm           | `NPMJS_TOKEN` or `NPMJS_TRUSTED_PUBLISHING` |                                                       |
| pypi.org      | PyPI          | `PYPI_TOKEN` or `PYPI_TRUSTED_PUBLISHING`   |                                                       |
| Maven Central | Gradle, Maven | `MAVEN_CENTRAL_TOKEN`                       | `MAVEN_CENTRAL_USERNAME`, `MAVEN_CENTRAL_SIGNING_KEY` |
| pkg.go.dev    | Go            | `PKG_GO_DEV_PUBLISHING`                     |                                                       |
| hex.pm        | rebar3, Gleam | `HEXPM_TOKEN`                               |                                                       |
| nuget.org     | NuGet         | `NUGET_TOKEN` or `NUGET_TRUSTED_PUBLISHING` | `NUGET_USERNAME` for trusted publishing               |

- crates.io: a Cargo `publish` list must include `crates-io`, or the package is skipped for crates.io. Cargo calls the git host's registry `flake-release`, so a `publish` list must include `flake-release` to publish there too.
- npmjs.com: the token is a [granular access token](https://docs.npmjs.com/about-access-tokens) with write access to the package. A stage-only token is recommended, with which versions are [staged](#npmjscom) for a maintainer to approve. A token with 2FA bypass publishes directly, but npm plans to end that and expire those tokens on [February 28, 2027](https://github.com/orgs/community/discussions/215216). Scoped packages are published with `--access public` unless `package.json` sets `publishConfig.access`, and the name is never rewritten to an owner scope.
- pypi.org: the token is a [PyPI API token](https://pypi.org/help/#apitoken), sent with the `__token__` username. Distributions classified `Private :: Do Not Upload` are skipped for pypi.org, which rejects them, but are still published to the git host's registry.
- Maven Central: the token is a [Central Portal user token](https://central.sonatype.org/publish/generate-portal-token/), and the group ID must be a verified namespace. flake-release builds the project into a local Maven repository with `mvn deploy` (passing `-Dgpg.skip=true`) or Gradle's `maven-publish` publications, so no Central-specific plugin is needed. It then adds MD5 and SHA-1 checksums and signs every file with `MAVEN_CENTRAL_SIGNING_KEY`, whose public key must be on a public key server. The bundle is uploaded through the [Publisher API](https://central.sonatype.org/publish/publish-portal-api/) for automatic publishing, and flake-release waits until it passes validation. The build must produce `-sources.jar` and `-javadoc.jar` artifacts for non-`pom` packaging, and the POM must declare `name`, `description`, `url`, `licenses`, `developers`, and `scm`, or inherit them from a parent POM. `SNAPSHOT` versions are rejected. A Maven build must publish its root `pom.xml` coordinates, while a Gradle build only needs to publish at least one artifact in its group at the release version, so a multi-project build can publish just its subprojects.
- pkg.go.dev: Go modules need no upload, since a version exists once its tag is pushed, so the repository must be publicly fetchable by the [Go module proxy](https://proxy.golang.org/) at the module path. flake-release fetches the version's `.info`, `.mod`, and `.zip` from proxy.golang.org, retrying while the proxy catches up with the tag, and looks it up in sum.golang.org. Because pkg.go.dev only lists new versions from index.golang.org eventually, which can take hours, flake-release then requests the version from pkg.go.dev like its "Request" button, and waits up to 10 minutes for it to be served. A proxy failure fails publication, while a failed checksum lookup or a version pkg.go.dev doesn't serve in time only warns. A version the proxy already has is not a conflict.
- hex.pm: the token is a [Hex API key](https://hex.pm/dashboard/keys) with the `api:write` permission. Erlang packages are published with `rebar3 hex publish`, which loads the [rebar3_hex](https://hex.pm/packages/rebar3_hex) plugin from hex.pm through a temporary global rebar3 config, so the project need not list it, and also publishes documentation when the `hex` config names a `doc` provider. Gleam packages are published with `gleam publish`, which also publishes documentation. Gleam asks for confirmation before publishing a `0.x` version, which flake-release gives, and names starting with `gleam_`, other than `gleam_community_`, are rejected, since Gleam reserves them for its core team. Some of Gleam's checks, such as for an unchanged default README or `main` function, only run when publishing. Both report success for a [staged release](https://hex.pm/docs/publish#staged-publishing) too, which hex.pm holds until a package owner approves it on the dashboard, as it does by default for packages created since staged publishing launched. So once a package is published, flake-release checks that hex.pm serves it. A staged release warns with its approval link and expiry and is still linked in the release. A rejected or expired staged release fails, and so does a release that hex.pm neither serves nor stages after about 25 seconds, without a link. Looking up a staged release needs a key with `api:read`, which `api:write` includes, from an owner of the package. See [staged releases](#staged-releases) for how releases that depend on a staged release are published.

  Hex packages can't have path dependencies, which a Gleam package in a monorepo uses to build against another package in the repository, such as `a = { path = "../a" }`. When another release in the same run publishes that package to hex.pm, with Gleam or rebar3, the staged `gleam.toml` takes it from hex.pm instead, from the version that release publishes up to the next major version, such as `a = ">= 1.2.3 and < 2.0.0"`, and its local entry is removed from `manifest.toml`. The package is then verified and published after that release, and skipped if it fails. Otherwise, the path dependency is taken from hex.pm from the version it is already released at: the `version` in its `gleam.toml`, or the literal `vsn` in its `.app.src`, read from the package's `src`, which must have a Git tag on `HEAD` or its ancestors. That tag's namespace must be the dependency's directory, or the nearest directory above it that has a tag for that version, as in [tag resolution](#release-tags), or the tag must be unscoped for a dependency at the root of the repository. A library with its own version can therefore stay a path dependency of a package that is released without it. A path dependency whose version has no such tag, such as an unreleased change, fails the release before any of it is published, and so does one published by the same release, since it couldn't be published first: give it its own [scoped tag](#scoped-release-tags) instead. A rebar3 package's name is read from its `.app.src`, for its `pkg_name` or application name, until it is built.

  rebar3 has no path dependencies, but a rebar3 package in a monorepo builds against another package in the repository by requiring it by its bare name in its `rebar.config`, `{deps, [a]}`, and linking it from `_checkouts`, such as `_checkouts/a -> ../../a`, which rebar3 builds instead of fetching it. flake-release treats such a dependency like a Gleam path dependency, with the directory the link points to as its path: in the staged `rebar.config`, the bare name becomes a requirement on Hex from the version another release in the same run publishes, or the version already released from that directory, up to the next major version, such as `{a, ">= 1.2.3 and < 2.0.0"}` (with `{pkg, Name}` when the checkout's `.app.src` sets a `pkg_name`), and the link is removed from the staged `_checkouts`, so rebar3 takes the dependency from hex.pm. The rest of `rebar.config`, comments included, is kept as it is. A link must be relative and stay in the package's `src`, as the release is built from that. A directory in `_checkouts`, rather than a link, is left alone, as is a dependency with a requirement of its own, `{a, "~> 1.2"}`, which keeps it. Every Hex dependency in the top-level `deps`, but not those of profiles, orders the release after a release that publishes it.

- nuget.org: the token is an [API key](https://learn.microsoft.com/en-us/nuget/nuget-org/publish-a-package#create-an-api-key) with a push scope for the package. nuget.org validates a version before serving it, which usually takes less than 15 minutes, and flake-release doesn't wait for that, except when a later release in the same run has a `PackageReference` to the package. Then it waits up to 30 minutes, and otherwise skips the dependent release, which a rerun publishes. A rerun while nuget.org still validates a version fails with a conflict, since nuget.org doesn't list the version yet.

##### Staged releases

hex.pm and npmjs.com can hold a version until a package maintainer with two-factor authentication approves it. Nothing in CI can approve it. The release succeeds with a warning that says how to approve it, and the version is linked in the release already, though the link only works once it is approved. A rerun doesn't publish it again.

###### npmjs.com

flake-release publishes with `npm publish`. When npmjs.com refuses because the credentials may only stage versions, as with a stage-only token, a token without 2FA bypass, or a trusted publisher that npmjs.com answers the same way, flake-release stages the version with [`npm stage publish`](https://docs.npmjs.com/staged-publishing) instead, which needs npm 11.15.0 or later. That works for new packages too, for which npmjs.com publishes a `0.0.0-stage` placeholder until the first version is approved. Any other failure still fails the release. A maintainer then approves the version in the Staged Packages tab on npmjs.com, which can approve several at once, or with the `npm stage approve` command in the warning.

npmjs.com accepts packages whose dependencies aren't public, so unlike on hex.pm, releases that depend on a staged version are staged in the same run, without waiting for its approval. Approving a batch isn't atomic, so check that every version went live. When approving versions one by one, start with the dependencies. A package whose `npm ci` installs the staged version from npmjs.com can't be verified until it is approved, so its release fails until then.

npmjs.com also validates every new version for a few minutes before it is public, even one published directly. flake-release doesn't wait for that, but says so when the version isn't public yet. If the version fails validation, only a rerun reports it. A rerun needs a token to ask npmjs.com whether a version is still being validated or waits for approval, so with trusted publishing it warns that it could be either.

###### hex.pm

hex.pm holds a release published with an API key as a [staged release](https://hex.pm/docs/publish#staged-publishing) until a package maintainer with two-factor authentication approves it on the dashboard, and the release expires after seven days if no one does. Nothing in CI can approve it. A new package's first release is always staged, since hex.pm requires approval for new public packages by default, and the setting only exists once the package does. A full owner can turn staged publishing off under the package's Settings › Staged publishing, so that later releases from CI go out at once. That gives up the protection approval gives against a leaked CI key. During an incident, hex.pm can also require approval for every public package published with a key, whatever the package's setting.

A release that depends on a staged release in the same run can't be verified or published until hex.pm serves its dependency. This happens when a Gleam package takes another package in the run from hex.pm, for example. By default, the dependent release is skipped with the dependency's approval link, and the run fails. After an owner approves the dependency, rerun the job. hex.pm already serves the dependency by then, so it isn't published again, and the dependent is published. A rerun before approval doesn't publish the staged release again either, and skips its dependents again.

Set `HEXPM_STAGED_TIMEOUT` to a duration, such as `30m`, to wait for approval in the same run instead, like `mix hex.publish --wait`. The approval link is printed as soon as the release is staged, and flake-release looks the release up every 15 seconds until hex.pm serves it. The wait ends when hex.pm serves it, when it is rejected or expires, or when the timeout passes, measured from when the release was staged. Once hex.pm serves it, its dependents are verified and published. Otherwise they are skipped as above. A staged release with no dependents in the run never waits.

##### Trusted publishing

npmjs.com, pypi.org, and nuget.org can authenticate with [trusted publishing](https://docs.pypi.org/trusted-publishers/) instead of a long-lived token: set `NPMJS_TRUSTED_PUBLISHING`, `PYPI_TRUSTED_PUBLISHING`, or `NUGET_TRUSTED_PUBLISHING` to `true` and leave the registry's token unset. The release job needs the `id-token: write` permission, and the package must have a trusted publisher configured for the repository and workflow ([npm](https://docs.npmjs.com/trusted-publishers), [PyPI](https://docs.pypi.org/trusted-publishers/adding-a-publisher/), [NuGet](https://learn.microsoft.com/en-us/nuget/nuget-org/trusted-publishing)). These registries only trust the OIDC issuers of specific CI providers, such as GitHub Actions, and not Forgejo's, so use a token there. On npmjs.com, a stage-only token keeps working there after direct publishing with tokens ends.

npm exchanges the workflow's ID token for a publish token, and publishes public packages from public repositories with provenance. pypi.org uploads always use uv. For nuget.org, flake-release exchanges the ID token for an API key that lasts an hour, which also needs `NUGET_USERNAME`, the profile name of the user who created the trusted publishing policy, even when an organization owns it. When a token is set instead, npm and uv ignore the workflow's ID token and publish with the token.

The same package published to two registries is staged separately for each, so a manifest rewritten for one registry is unchanged for the other.

#### Source discovery

For each requested Nix package, flake-release evaluates `.#<package>.src` and looks only at that source root for the requested manifests. If the package sets `sourceRoot` to a directory within its source, such as `"${src.name}/my-package"`, flake-release looks in that directory instead:

| Kind   | Root manifest                                             |
| ------ | --------------------------------------------------------- |
| Go     | `go.mod`                                                  |
| Cargo  | `Cargo.toml`                                              |
| Gradle | `build.gradle` or `build.gradle.kts`                      |
| Maven  | `pom.xml`                                                 |
| npm    | `package.json`                                            |
| PyPI   | `pyproject.toml`, or `*.whl` files                        |
| rebar3 | `rebar.config`                                            |
| Gleam  | `gleam.toml`                                              |
| Swift  | `Package.swift`                                           |
| NuGet  | `*.csproj`, `*.fsproj`, or `*.vbproj`, or `*.nupkg` files |

Manifest discovery is not recursive. Sources shared by multiple Nix package attributes with the same `sourceRoot` are published only once per package kind. Evaluated sources are copied in full to writable temporary staging directories before package tools run in the manifest's directory, so files outside `sourceRoot` remain available.

A PyPI source without a `pyproject.toml` can hold [prebuilt wheels](#prebuilt-wheels) instead. When it has both, the project is built from its `pyproject.toml` and the wheels are ignored. Likewise, a NuGet source without a project can hold [prebuilt packages](#prebuilt-nuget-packages).

Manifests that opt out of publishing are skipped: an npm `package.json` with `"private": true`, and a `Cargo.toml` that sets `publish = false`, only defines a workspace, or has a `publish` list without the registry's name: `flake-release` for the git host's registry, and `crates-io` for crates.io. For pypi.org, a project whose distributions have the `Private :: Do Not Upload` classifier is skipped too. So is a .NET project that isn't packable, because it sets `<IsPackable>false</IsPackable>` or is a test, web, or worker project, which aren't packable by default. Applications and libraries are. Any other discovered manifest must be publishable and match the release version, so opt out of publishing packages that are not meant for a registry. A Gradle build and a Maven `pom.xml` with the same coordinates in one source are rejected as duplicates for the same registry. A source with both `rebar.config` and `gleam.toml` is published to hex.pm once. When it has Gleam modules, `.gleam` files under `src`, it is published with Gleam only, since Gleam projects can only import the Gleam modules of a package Gleam published, while rebar3 and mix projects can build that package too. Otherwise it is published with rebar3 only, since the `gleam.toml` usually only lets Gleam build it as a path dependency.

##### Prebuilt wheels

A project with platform-specific wheels, such as an executable that Nix cross-compiles for each platform, can be published to PyPI from a package whose `src` is a derivation with the wheels at its root, or in its `sourceRoot`:

```nix
stdenvNoCC.mkDerivation {
  pname = "example-pypi";
  version = "1.2.3";
  # example-1.2.3-py3-none-manylinux2014_x86_64.whl, example-1.2.3-py3-none-win_amd64.whl, …
  src = wheels;
  # …
}
```

Every `*.whl` file there is published as it is, as one package, without building anything. Other files, such as source distributions, are ignored. The wheels must all have the same name and version, and are otherwise checked, looked up, and uploaded like distributions that flake-release builds.

##### Prebuilt NuGet packages

A package whose `src` is a derivation with `.nupkg` files at its root, or in its `sourceRoot`, is published from them as they are, without `dotnet`. There must be one package, along with the packages of its runtimes when it is a .NET tool, which must have the same version. A `.snupkg` file with the same name as a `.nupkg` file is pushed as its symbol package, and symbol packages in the older `.symbols.nupkg` format are ignored.

#### Tools and versions

Package ecosystem tools are used from `PATH` when available:

- Go requires `go`
- Cargo requires `cargo`
- Gradle requires `gradle` or `gradlew` wrapper, for Maven Central too
- Maven requires `mvn` or `mvnw` wrapper, for Maven Central too
- npm requires `npm`; when `package-lock.json` exists, `npm ci` installs dependencies before publishing
- PyPI requires `uv`, or `python3` with the `build` and `twine` modules; `uv` is preferred when it is on `PATH`
- rebar3 requires `rebar3`
- Gleam requires `gleam` and Erlang's `escript`, and `rebar3` for dependencies built with it
- NuGet requires `dotnet` from the .NET SDK 8 or later, in the version that the project needs; [prebuilt packages](#prebuilt-nuget-packages) require no tools
- Swift requires no tools, since `Package.swift` is read and the package archived without the Swift toolchain

A tool missing from `PATH` is built from the flake's `nixpkgs` input, or from the `nixpkgs` flake registry entry when the flake has no such input, along with the toolchain it needs (for example, `rustc` and a C compiler for `cargo`, or `python3` for `uv`), so the stock Docker action can publish packages too. Tools that can't be found or built are fatal instead of silently skipping publication.

Package versions are strict: Go publishes the exact release tag, including a leading `v`; Cargo, Gradle, Maven, npm, rebar3, Gleam, Swift, NuGet, and every PyPI artifact must match the release tag after removing one leading `v`, and the `version` of every flake package built from their source, when it sets one. Before verifying a release's packages, flake-release asks each registry whether it already has the version, as when an earlier run published it before failing. A version the registry already has is neither verified nor published again, and is still linked in the release. Rerunning a release therefore picks up where the last run stopped, and its dependents are published. A package that only knows its identity once it is built, such as a rebar3 package, is looked up just before it is published. A PyPI version that the registry has only some of the distributions of gets only the missing ones uploaded. A Gradle build, which may publish only its subprojects, is asked for the coordinates of its Maven publications with a task that flake-release adds through an init script, and a registry has the version once it has every one of them, on Maven Central too. A Gradle version that the git host's registry has only some of the publications of gets only the missing ones published, each with its own publish task, such as `:runtime:publishMavenPublicationToFlakeReleaseRepository`. Maven Central can have only some of them because the build doesn't publish the others, such as those of a project that is released from its own directory. flake-release then builds the version and uploads only the artifacts that Maven Central lacks, or nothing when it has all that the build publishes. A Maven project is looked up only at its own coordinates, even though `mvn deploy` also deploys the modules it lists, so a version whose root project the registry has counts as published even when some of its modules are missing. Each registry is asked through its own API:

| Registry         | Looked up through                                                                    |
| ---------------- | ------------------------------------------------------------------------------------ |
| Cargo, crates.io | the sparse index                                                                     |
| npm              | the package's metadata                                                               |
| npmjs.com        | the package's metadata, then the version's [status](#npmjscom), which needs a token  |
| PyPI, pypi.org   | the project's page in the simple index                                               |
| Go               | the module proxy's `.info` of the version                                            |
| Maven and Gradle | the version's POM, for Gradle at the coordinates of each of the build's publications |
| Maven Central    | the Publisher API, which needs `MAVEN_CENTRAL_USERNAME` and `MAVEN_CENTRAL_TOKEN`    |
| pkg.go.dev       | the version's page                                                                   |
| hex.pm           | the release, then its [staged release](#staged-releases)                             |
| Swift            | the version's release metadata                                                       |
| NuGet, nuget.org | the package's versions, at the address in the registry's service index               |

A lookup that fails only warns, and the version is published. If the registry then refuses it as a duplicate, such as with an HTTP 409 response from a Go registry, that conflict fails publication. `DELETE_OLD_RELEASE_ARTIFACTS` does not delete package registry versions.

With `--dry-run` or `DRY_RUN=true`, nothing is written to a registry and old artifacts aren't cleaned up. When `PACKAGE_REGISTRY_TOKEN` or a public registry is enabled, a dry run still does the following, without uploading anything:

- discovers sources and checks for required tools
- looks up versions that registries already have, which a dry run doesn't verify, and only reports a failed lookup
- validates package metadata and versions
- prepares Go and Swift archives
- runs `cargo publish --dry-run` and `npm publish --dry-run`
- builds PyPI distributions, unless the source has prebuilt wheels, and checks them with `twine check` or `uv publish --dry-run`
- builds Hex packages with `rebar3 hex build` and `rebar3 hex publish --dry-run`, or `gleam export hex-tarball`
- builds NuGet packages with `dotnet pack`
- generates Maven and Gradle registry authentication
- builds, validates, and signs Maven Central bundles, so `MAVEN_CENTRAL_SIGNING_KEY` is required, but `MAVEN_CENTRAL_USERNAME` is not

Since a dry run publishes nothing, a package that depends on a package from an earlier release in the same run skips its registry dry run or build.

## Install

### Action

Check out the full Git history and tags with `fetch-depth: 0`. flake-release uses them to find the tag for each package's version and the previous release tag for the changelog. A shallow checkout misses tags and produces an incomplete changelog.

```yaml
- name: Checkout
  uses: actions/checkout@v7
  with:
    fetch-depth: 0

- name: Release
  uses: spotdemo4/flake-release@v0.59.0
  with:
    packages: # default: all
    git_type: # default: detected
    git_repository: # default: ${{ github.repository }}
    git_server_url: # default: ${{ github.server_url }}
    git_actor: # default: ${{ github.actor }}
    git_token: # default: ${{ github.token }}
    git_upstream_url: # repository that changelog #123 references link to; default: fork parent, pull mirror source, or homepage
    github_token: # github.com token for Nix; default: git_token when releasing to github.com
    container_registry: # default: ghcr.io on GitHub, server host otherwise
    container_registry_username: # default: ${{ github.actor }}
    container_registry_password: # default: ${{ github.token }}
    package_registry_owner: # default: repository owner
    package_registry_url: # default: host-specific registry
    package_registry_username: # default: ${{ github.actor }}
    package_registry_token: # dedicated package write token; enables package publishing
    crates_io_token: # enables publishing to crates.io
    npmjs_token: # enables publishing to npmjs.com
    npmjs_trusted_publishing: # publish to npmjs.com with trusted publishing; default: false
    pypi_token: # enables publishing to pypi.org
    pypi_trusted_publishing: # publish to pypi.org with trusted publishing; default: false
    maven_central_username: # Central Portal user token username
    maven_central_token: # Central Portal user token password; enables publishing to Maven Central
    maven_central_signing_key: # ASCII-armored PGP private key
    maven_central_signing_password: # passphrase for the signing key
    pkg_go_dev_publishing: # publish Go modules to pkg.go.dev; default: false
    hexpm_token: # enables publishing to hex.pm
    nuget_token: # enables publishing to nuget.org
    nuget_trusted_publishing: # publish to nuget.org with trusted publishing; default: false
    nuget_username: # nuget.org user who created the trusted publishing policy
    delete_old_release_artifacts: # false (default), true, or a count including current (e.g. "2")
    android_signing_keystore: # base64-encoded keystore; enables signing unsigned APKs
    android_signing_keystore_password: # password for the keystore
    android_signing_key_alias: # default: the keystore's only key
    android_signing_key_password: # default: android_signing_keystore_password
    bundle_appimage: # default: false
```

### Nix

```sh
nix run github:spotdemo4/flake-release
```

#### Flake

```nix
inputs = {
    flake-release = {
        url = "github:spotdemo4/flake-release";
    };
};

outputs = { nixpkgs, flake-release, ... }: {
    devShells.x86_64-linux.default = nixpkgs.legacyPackages.x86_64-linux.mkShell {
        packages = [ flake-release.packages.x86_64-linux.default ];
    };
}
```

also available from the [nix user repository](https://nur.nix-community.org/repos/trev/) as `nur.repos.trev.flake-release`

### Docker

```sh
docker run -it \
  -v "$(pwd):/app" \
  -w /app \
  -v "$HOME/.ssh:/root/.ssh" \
  -e GIT_TOKEN=... \
  -e GIT_REPOSITORY=... \
  -e CONTAINER_REGISTRY=... \
  -e CONTAINER_REGISTRY_USERNAME=... \
  -e CONTAINER_REGISTRY_PASSWORD=... \
  -e PACKAGE_REGISTRY_TOKEN=... \
  -e BUNDLE_APPIMAGE=true \
  ghcr.io/spotdemo4/flake-release:0.59.0
```

### Downloads

https://trev.zip/llc/flake-release/releases

## Contributing

see [CONTRIBUTING.md](CONTRIBUTING.md) for requirements and getting started
