package flakerelease

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

type packageKind string

const (
	packageGo     packageKind = "go"
	packageCargo  packageKind = "cargo"
	packageNPM    packageKind = "npm"
	packagePyPI   packageKind = "pypi"
	packageMaven  packageKind = "maven"
	packageGradle packageKind = "gradle"
	packageRebar3 packageKind = "rebar3"
	packageGleam  packageKind = "gleam"
	packageSwift  packageKind = "swift"
	packageNuGet  packageKind = "nuget"
)

var packageManifests = map[packageKind]string{
	packageGo:     "go.mod",
	packageCargo:  "Cargo.toml",
	packageNPM:    "package.json",
	packagePyPI:   "pyproject.toml",
	packageMaven:  "pom.xml",
	packageGradle: "build.gradle",
	packageRebar3: "rebar.config",
	packageGleam:  "gleam.toml",
	packageSwift:  "Package.swift",
}

// packageManifestCandidates returns the file name patterns that a source root is searched
// for to find a package of kind, in order of preference.
func packageManifestCandidates(kind packageKind) []string {
	switch kind {
	case packageGradle:
		return []string{"build.gradle", "build.gradle.kts"}
	case packagePyPI:
		return []string{packageManifests[packagePyPI], pyPIWheelPattern}
	case packageNuGet:
		return append(slices.Clone(nuGetProjectPatterns), nuGetPackagePattern)
	default:
		if manifest, ok := packageManifests[kind]; ok {
			return []string{manifest}
		}
		return nil
	}
}

// findPackageManifest returns the path of the manifest in dir for a package of kind, or
// an empty string when there is none.
func findPackageManifest(dir string, kind packageKind) string {
	for _, candidate := range packageManifestCandidates(kind) {
		if files := matchingFiles(dir, candidate); len(files) > 0 {
			return files[0]
		}
	}
	return ""
}

// matchingFiles returns the paths of the files directly in dir whose names match
// pattern, sorted by name. A directory that can't be read has none.
func matchingFiles(dir string, pattern string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if matched, err := filepath.Match(pattern, entry.Name()); err == nil && matched && isFile(path) {
			files = append(files, path)
		}
	}
	return files
}

// packageRegistry is a registry that packages are published to. The zero value is the
// git host's own package registry, configured by PACKAGE_REGISTRY_*.
type packageRegistry string

const (
	registryHost         packageRegistry = ""
	registryCratesIO     packageRegistry = "crates-io"
	registryNPMJS        packageRegistry = "npmjs"
	registryPyPI         packageRegistry = "pypi"
	registryMavenCentral packageRegistry = "maven-central"
	registryPkgGoDev     packageRegistry = "pkg-go-dev"
	registryHexPM        packageRegistry = "hexpm"
	registryNuGetOrg     packageRegistry = "nuget"
)

func packageRegistryName(registry packageRegistry, provider releaseProvider) string {
	switch registry {
	case registryCratesIO:
		return "crates.io"
	case registryNPMJS:
		return "npmjs.com"
	case registryPyPI:
		return "pypi.org"
	case registryMavenCentral:
		return "Maven Central"
	case registryPkgGoDev:
		return "pkg.go.dev"
	case registryHexPM:
		return "hex.pm"
	case registryNuGetOrg:
		return "nuget.org"
	default:
		return releaseProviderName(provider)
	}
}

// packageTarget is a registry and the package kinds discovered for it.
type packageTarget struct {
	registry packageRegistry
	kinds    []packageKind
}

type packagePublication struct {
	kind     packageKind
	registry packageRegistry
	// root is the root of the package's src, which is the repository root when src is
	// the repository, and source is the package's directory within it.
	root   string
	source string
	dir    string
	// manifest is the file the package was discovered by, which for prebuilt PyPI
	// wheels or NuGet packages is the first of them.
	manifest  string
	name      string
	version   string
	artifacts []string
	// runtimeNames are the names of the packages that a .NET tool's project may be packed
	// into for its runtimes, which are only certain once it is packed.
	runtimeNames []string
	// nixPackages are the flake packages built from this source.
	nixPackages []nixPackageVersion
	// publishArgs are extra arguments for the registry's publish command.
	publishArgs []string
	// publishTasks are the Gradle tasks that publish only the publications the git
	// host's registry lacks, when it already has some of them. Every publication is
	// published when it is empty.
	publishTasks []string
	// manifestName is the name other manifests depend on the package by, which differs
	// from name when the package is renamed for its registry.
	manifestName string
	// dependencies are the names of the packages of the same ecosystem that the
	// package needs from its registry, as far as its manifest declares them.
	dependencies []string
	// localDependencies are the dependencies that verification doesn't need from the
	// registry, such as .NET project references, which are built from their source. They
	// only order releases.
	localDependencies []string
	// pathDependencies maps the dependencies that the manifest takes from a local path
	// to that path. A registry refuses them, so they must be replaced with registry
	// requirements before publishing: on packages released in the same run, or on the
	// versions already released from those paths.
	pathDependencies map[string]string
	published        bool
	// checked is set once the registry was asked whether it already has the version.
	checked bool
	// served is set when the registry already has the version, so it is neither
	// verified nor published again.
	served bool
	// partlyServed is set when Maven Central has some of the publications that a Gradle
	// build lists. Verification then builds the version to find what is missing.
	partlyServed bool
	// staged is the release that hex.pm holds until a package owner approves it.
	// Dependents in the run wait for its approval until approvalDeadline, and
	// approvalErr records why a wait ended without it.
	staged           *hexPMStagedRelease
	approvalDeadline time.Time
	approvalErr      error
	// indexingDeadline is set when the version was pushed to nuget.org, which only serves
	// it once it is validated. Dependents in the run wait for that until then.
	indexingDeadline time.Time
	// npm is set when npmjs.com has the version but does not serve it yet, because it is
	// still validating it or holds it until a maintainer approves it. Dependents don't
	// wait for it, since npmjs.com accepts packages whose dependencies aren't public.
	npm *npmVersion
}

// nixPackageVersion is a flake package and the version it evaluates to, empty when unset.
type nixPackageVersion struct {
	pkg     string
	version string
}

// errPackageNotPublishable marks a manifest that opts out of publishing, such as a
// private package.json. Discovered manifests with it are skipped; requested ones fail.
var errPackageNotPublishable = errors.New("package is not publishable")

type packagePublicationSet struct {
	cfg          config
	provider     releaseProvider
	releaseTag   releaseTag
	temporaryDir string
	packages     []packagePublication
	commands     packageCommandRunner
	// explicit is set when the deprecated PUBLISH_PACKAGES selected the host package kinds.
	explicit bool
	signer   *openpgp.Entity
	// gradlePublications caches the listing of each Gradle source's Maven publications,
	// which every registry's lookup of it needs.
	gradlePublications map[string]gradlePublicationListing
	// nuGetIndexes caches the endpoints of each NuGet registry.
	nuGetIndexes map[packageRegistry]nuGetResources
}

func applyPackageRegistryDefaults(cfg *config, provider releaseProvider) {
	if cfg.packageRegistryOwner == "" && cfg.gitRepository != "" {
		if repository, err := parseRepository(cfg.gitRepository); err == nil {
			cfg.packageRegistryOwner = repository.owner
		}
	}
	if cfg.packageRegistryURL == "" {
		switch provider {
		case releaseGitHub:
			cfg.packageRegistryURL = "https://npm.pkg.github.com"
		case releaseGitea, releaseForgejo:
			cfg.packageRegistryURL = cfg.gitServerURL
		}
	}
	if cfg.packageRegistryUsername == "" {
		cfg.packageRegistryUsername = cfg.gitActor
	}
}

// preparePackagePublications discovers the package manifests in each flake package's source.
// nixVersions maps flake packages to their evaluated version, which each manifest must match.
func preparePackagePublications(cfg config, provider releaseProvider, tag releaseTag, nixPackages []string, nixVersions map[string]string) (*packagePublicationSet, error) {
	return preparePackagePublicationsWith(cfg, provider, tag, nixPackages, nixVersions, nixPkgSrc, execPackageCommandRunner{})
}

func preparePackagePublicationsWith(cfg config, provider releaseProvider, tag releaseTag, nixPackages []string, nixVersions map[string]string, packageSource func(string) (nixSource, error), commands packageCommandRunner) (*packagePublicationSet, error) {
	targets, explicit, err := selectPackageTargets(cfg, provider)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, nil
	}
	if explicit {
		if err := validatePackageRegistryConfig(cfg, provider, targets[0].kinds); err != nil {
			return nil, err
		}
	}

	temporaryDir, err := os.MkdirTemp("", "flake-release-packages-")
	if err != nil {
		return nil, err
	}
	set := &packagePublicationSet{
		cfg:          cfg,
		provider:     provider,
		releaseTag:   tag,
		temporaryDir: temporaryDir,
		commands:     commands,
		explicit:     explicit,
	}
	cleanup := true
	defer func() {
		if cleanup {
			set.Close()
		}
	}()

	section("Discovering package publications")
	type registryKind struct {
		registry packageRegistry
		kind     packageKind
	}
	seenSources := map[string]bool{}
	foundKinds := map[registryKind]bool{}
	for index, nixPackage := range nixPackages {
		item("%s", nixPackage)
		src, err := packageSource(nixPackage)
		if err != nil {
			return nil, err
		}
		if src.root == "" {
			detail("source: unavailable")
			continue
		}
		detail("source: %s", src.root)
		if src.subdir != "" {
			detail("source root: %s", src.subdir)
		}
		root, err := filepath.EvalSymlinks(src.root)
		if err != nil {
			return nil, fmt.Errorf("resolving source for %s: %w", nixPackage, err)
		}
		root, err = filepath.Abs(root)
		if err != nil {
			return nil, err
		}
		// Packages often share one repository-wide src and differ only in sourceRoot.
		source := filepath.Join(root, src.subdir)
		nixVersion := nixPackageVersion{pkg: nixPackage, version: nixVersions[nixPackage]}
		if seenSources[source] {
			status("source already staged; skipping duplicate")
			for index := range set.packages {
				if set.packages[index].source == source {
					set.packages[index].nixPackages = append(set.packages[index].nixPackages, nixVersion)
				}
			}
			continue
		}
		seenSources[source] = true

		for _, target := range targets {
			for _, kind := range target.kinds {
				manifest := findPackageManifest(source, kind)
				if manifest == "" {
					continue
				}
				if skipHexKind(source, kind, target.kinds) {
					continue
				}
				// Stage the whole src so paths outside sourceRoot, such as shared test data, still resolve.
				// Each registry gets its own copy, since preflight may rewrite manifests for it.
				stagedName := fmt.Sprintf("source-%d-%s", index+1, kind)
				if target.registry != registryHost {
					stagedName += "-" + string(target.registry)
				}
				staged := filepath.Join(set.temporaryDir, stagedName)
				if err := copyWritableTree(root, staged); err != nil {
					return nil, fmt.Errorf("staging %s source %s: %w", kind, root, err)
				}
				dir := filepath.Join(staged, src.subdir)
				foundKinds[registryKind{target.registry, kind}] = true
				set.packages = append(set.packages, packagePublication{
					kind:        kind,
					registry:    target.registry,
					root:        root,
					source:      source,
					dir:         dir,
					manifest:    filepath.Join(dir, filepath.Base(manifest)),
					nixPackages: []nixPackageVersion{nixVersion},
				})
			}
		}
	}

	if !explicit && len(set.packages) == 0 {
		status("no package manifests found")
		return nil, nil
	}
	for targetIndex, target := range targets {
		discovered := make([]packageKind, 0, len(target.kinds))
		for _, kind := range target.kinds {
			if foundKinds[registryKind{target.registry, kind}] {
				discovered = append(discovered, kind)
				continue
			}
			if explicit && targetIndex == 0 {
				candidates := packageManifestCandidates(kind)
				manifestDisplay := strings.Join(candidates, " or ")
				if manifestDisplay == "" {
					manifestDisplay = string(kind)
				}
				return nil, fmt.Errorf("PUBLISH_PACKAGES requested %q, but no %s was found at an evaluated source root", kind, manifestDisplay)
			}
		}
		if len(discovered) == 0 || (explicit && targetIndex == 0) {
			continue
		}
		if target.registry == registryHost {
			err = validatePackageRegistryConfig(cfg, provider, discovered)
		} else {
			err = validatePublicRegistryConfig(cfg, target.registry)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := set.preflight(); err != nil {
		return nil, err
	}
	if len(set.packages) == 0 {
		return nil, nil
	}

	cleanup = false
	return set, nil
}

// skipHexKind reports whether a source should not be published as kind, as explained by
// hexKindSkipReason, and logs why.
func skipHexKind(source string, kind packageKind, kinds []packageKind) bool {
	reason := hexKindSkipReason(source, kind, kinds)
	if reason != "" {
		status("%s", reason)
	}
	return reason != ""
}

// hexKindSkipReason returns why a source with both rebar.config and gleam.toml should not
// be published as kind, or "" when it should, since one package can only be published to
// Hex once. A source with Gleam modules is published with Gleam, since a rebar3 package's
// Gleam modules can't be imported by Gleam projects, while Gleam's package also builds
// with rebar3 and mix. Otherwise the gleam.toml usually only lets Gleam build the rebar3
// project as a path dependency, so it is published with rebar3.
func hexKindSkipReason(source string, kind packageKind, kinds []packageKind) string {
	if kind != packageGleam && kind != packageRebar3 {
		return ""
	}
	for _, other := range []packageKind{packageGleam, packageRebar3} {
		if !slices.Contains(kinds, other) || !isFile(filepath.Join(source, packageManifests[other])) {
			return ""
		}
	}
	gleamModules := hasGleamModules(source)
	switch {
	case kind == packageGleam && !gleamModules:
		return "gleam.toml is next to rebar.config without Gleam modules in src; publishing with rebar3 only"
	case kind == packageRebar3 && gleamModules:
		return "rebar.config is next to gleam.toml with Gleam modules in src; publishing with Gleam only"
	default:
		return ""
	}
}

// hasGleamModules reports whether the Gleam project in dir has modules in src, the
// only directory Gleam publishes modules from.
func hasGleamModules(dir string) bool {
	found := false
	// A missing src, or an unreadable directory in it, ends the walk without modules.
	_ = filepath.WalkDir(filepath.Join(dir, "src"), func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".gleam") {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func (set *packagePublicationSet) Close() {
	if set != nil && set.temporaryDir != "" {
		deletePath(set.temporaryDir)
		set.temporaryDir = ""
	}
}

// preflight reads and validates each publication's metadata. It needs nothing from the
// registries, so every release in a run is preflighted before any is published.
func (set *packagePublicationSet) preflight() error {
	section("Preflighting package publications")
	identities := map[string]string{}
	publishable := set.packages[:0]
	for index := range set.packages {
		publication := &set.packages[index]
		registry := packageRegistryName(publication.registry, set.provider)
		item("%s for %s from %s", publication.kind, registry, publication.source)
		status("validating package")
		if err := publication.preflight(set); err != nil {
			explicit := set.explicit && publication.registry == registryHost
			if !explicit && errors.Is(err, errPackageNotPublishable) {
				status("skipping: %v", err)
				continue
			}
			return fmt.Errorf("preflighting %s package for %s at %s: %w", publication.kind, registry, publication.source, err)
		}
		if publication.manifestName == "" {
			publication.manifestName = publication.name
		}
		// Some packages only know their identity once verification builds them.
		if publication.name != "" {
			if err := set.validatePublication(publication, identities); err != nil {
				return err
			}
		}
		publishable = append(publishable, *publication)
	}
	set.packages = orderPublications(publishable)
	return nil
}

// orderPublications orders the publications of a release so that each follows those it
// depends on in the same registry, otherwise keeping their order.
func orderPublications(publications []packagePublication) []packagePublication {
	dependencies := make([][]int, len(publications))
	for index, publication := range publications {
		for provider, provided := range publications {
			if provider != index && provided.registry == publication.registry && packageEcosystem(provided.kind) == packageEcosystem(publication.kind) && slices.Contains(publication.dependencies, provided.manifestName) {
				dependencies[index] = append(dependencies[index], provider)
			}
		}
	}
	ordered := make([]packagePublication, 0, len(publications))
	for _, index := range orderByDependencies(dependencies, func(index int) {
		warn("%s package %s depends on a package that depends on it; publishing it in the order listed", publications[index].kind, publications[index].name)
	}) {
		ordered = append(ordered, publications[index])
	}
	return ordered
}

// verify runs each publication's registry dry run or build, which may need packages
// from the registry. It runs just before the release publishes, so dependencies
// published by earlier releases in the same run are available. A dry run publishes
// nothing, so a publication whose dependencies are released earlier in the same run,
// as reported by unpublished, is not verified then.
func (set *packagePublicationSet) verify(unpublished func(packagePublication) []string) error {
	if set == nil {
		return nil
	}
	section("Verifying package publications")
	identities := map[string]string{}
	for index := range set.packages {
		publication := &set.packages[index]
		registry := packageRegistryName(publication.registry, set.provider)
		item("%s %s for %s", publication.kind, firstNonEmpty(publication.name, publication.source), registry)
		if publication.served || publication.staged != nil || publication.npm != nil {
			status("%s already has it; skipping verification", registry)
		} else {
			if unpublished != nil && publication.verifier() != nil {
				if pending := unpublished(*publication); len(pending) > 0 {
					status("dry run: skipping verification, which needs %s from an earlier release", strings.Join(pending, ", "))
					continue
				}
			}
			if err := publication.verify(set); err != nil {
				return fmt.Errorf("verifying %s package for %s at %s: %w", publication.kind, registry, publication.source, err)
			}
		}
		if publication.manifestName == "" {
			publication.manifestName = publication.name
		}
		if err := set.validatePublication(publication, identities); err != nil {
			return err
		}
	}
	return nil
}

// validatePublication checks a publication's version against its git tag and flake
// packages, and that no other publication in identities has the same registry identity.
func (set *packagePublicationSet) validatePublication(publication *packagePublication, identities map[string]string) error {
	registry := packageRegistryName(publication.registry, set.provider)
	detail("name: %s", publication.name)
	detail("version: %s", publication.version)
	if err := publication.validateNixVersions(); err != nil {
		return err
	}
	expectedVersion := set.releaseTag.version
	if publication.kind == packageGo {
		expectedVersion = set.releaseTag.versionTag
	}
	if publication.version != expectedVersion {
		return fmt.Errorf("%s package %s version %q does not match git tag %q", publication.kind, publication.name, publication.version, expectedVersion)
	}
	identity := publicationIdentity(*publication)
	if previousSource, exists := identities[identity]; exists {
		return fmt.Errorf("duplicate %s package %s@%s for %s discovered at %s and %s", publication.kind, publication.name, publication.version, registry, previousSource, publication.source)
	}
	identities[identity] = publication.source
	return nil
}

// validateNixVersions checks that the flake packages built from the publication's source
// evaluate to the version its manifest declares. Go modules take their version from the
// git tag rather than a manifest, so they have nothing to compare.
func (publication *packagePublication) validateNixVersions() error {
	if publication.kind == packageGo {
		return nil
	}
	for _, nixPackage := range publication.nixPackages {
		if nixPackage.version != "" && nixPackage.version != publication.version {
			return fmt.Errorf("%s package %s version %q does not match nix package %s version %q", publication.kind, publication.name, publication.version, nixPackage.pkg, nixPackage.version)
		}
	}
	return nil
}

func publicationIdentity(publication packagePublication) string {
	name := publication.name
	switch publication.kind {
	case packagePyPI:
		name = normalizePyPIName(name)
	case packageSwift, packageNuGet:
		name = strings.ToLower(name)
	}
	return string(publication.registry) + "\x00" + string(packageEcosystem(publication.kind)) + "\x00" + name + "\x00" + publication.version
}

// packageEcosystem returns the kind whose packages share a namespace and can depend on
// each other: Gradle and Maven publish to the same Maven registry, and rebar3 and Gleam
// to Hex.
func packageEcosystem(kind packageKind) packageKind {
	switch kind {
	case packageGradle:
		return packageMaven
	case packageGleam:
		return packageRebar3
	default:
		return kind
	}
}

func (set *packagePublicationSet) publish() error {
	if set == nil {
		return nil
	}
	section("Publishing packages")
	for index := range set.packages {
		publication := &set.packages[index]
		registry := packageRegistryName(publication.registry, set.provider)
		item("%s %s@%s to %s", publication.kind, publication.name, publication.version, registry)
		// Packages that only know their identity once verification builds them are
		// looked up in their registry now.
		if !publication.checked && !set.cfg.dryRun {
			if err := set.checkRegistry(publication); err != nil {
				return fmt.Errorf("checking %s package %s@%s on %s: %w", publication.kind, publication.name, publication.version, registry, err)
			}
		}
		switch {
		case publication.served:
			status("already published; skipping publish")
			publication.published = true
			// An earlier run may have failed to link it.
			set.linkRepository(publication)
			continue
		case publication.staged != nil:
			// Approving the staged release publishes it, so it is linked.
			itemWarn("%s", publication.staged.pending(publication.name, publication.version))
			publication.published = true
			continue
		case publication.npm != nil:
			publication.npm.report(publication.name, publication.version)
			publication.published = true
			continue
		case set.cfg.dryRun:
			status("dry run: validated package; skipping publish")
			continue
		}
		status("publishing package")
		if err := publication.publish(set); err != nil {
			return fmt.Errorf("publishing %s package %s@%s to %s: %w", publication.kind, publication.name, publication.version, registry, err)
		}
		// A package the registry does not serve is not linked in the release.
		staged, err := publication.confirm(set)
		if err != nil {
			return fmt.Errorf("confirming %s package %s@%s on %s: %w", publication.kind, publication.name, publication.version, registry, err)
		}
		if staged != nil {
			set.stage(publication, staged)
		}
		publication.published = true
		set.linkRepository(publication)
	}
	return nil
}

// preflight reads the publication's identity and dependencies from its manifest.
func (publication *packagePublication) preflight(set *packagePublicationSet) error {
	if publication.registry == registryMavenCentral {
		return preflightMavenCentralPackage(set, publication)
	}
	switch publication.kind {
	case packageGo:
		return preflightGoPackage(set, publication)
	case packageCargo:
		return preflightCargoPackage(set, publication)
	case packageNPM:
		return preflightNPMPackage(set, publication)
	case packagePyPI:
		return preflightPyPIPackage(set, publication)
	case packageMaven:
		return preflightMavenPackage(set, publication)
	case packageGradle:
		return preflightGradlePackage(set, publication)
	case packageRebar3:
		return preflightRebar3Package(set, publication)
	case packageGleam:
		return preflightGleamPackage(set, publication)
	case packageSwift:
		return preflightSwiftPackage(set, publication)
	case packageNuGet:
		return preflightNuGetPackage(set, publication)
	default:
		return fmt.Errorf("unsupported package kind %q", publication.kind)
	}
}

// verify runs the publication's registry dry run or build.
func (publication *packagePublication) verify(set *packagePublicationSet) error {
	if verify := publication.verifier(); verify != nil {
		return verify(set, publication)
	}
	return nil
}

// verifier returns the publication's registry dry run or build, or nil when preflight
// checks everything.
func (publication *packagePublication) verifier() func(*packagePublicationSet, *packagePublication) error {
	if publication.registry == registryMavenCentral {
		return verifyMavenCentralPackage
	}
	switch publication.kind {
	case packageCargo:
		return verifyCargoPackage
	case packageNPM:
		return verifyNPMPackage
	case packageRebar3:
		return verifyRebar3Package
	case packageGleam:
		return verifyGleamPackage
	case packageNuGet:
		return verifyNuGetPackage
	default:
		return nil
	}
}

// resolvePathDependencies replaces the publication's path dependencies in its staged
// manifest with registry requirements starting at the versions given by name.
func (publication *packagePublication) resolvePathDependencies(versions map[string]string) error {
	switch publication.kind {
	case packageGleam:
		return rewriteGleamPathDependencies(publication, versions)
	case packageRebar3:
		return rewriteRebar3PathDependencies(publication, versions)
	default:
		return fmt.Errorf("%s packages can't replace path dependencies", publication.kind)
	}
}

// pathDependencyManifestVersion returns the version that the manifest of the path
// dependency in dir declares.
func (publication *packagePublication) pathDependencyManifestVersion(dir string) (string, error) {
	switch publication.kind {
	case packageGleam, packageRebar3:
		return hexPathDependencyVersion(dir)
	default:
		return "", fmt.Errorf("%s packages can't read path dependency versions", publication.kind)
	}
}

func (publication *packagePublication) publish(set *packagePublicationSet) error {
	switch publication.registry {
	case registryMavenCentral:
		return publishMavenCentralPackage(set, publication)
	case registryPkgGoDev:
		return publishPkgGoDevPackage(publication)
	}
	switch publication.kind {
	case packageGo:
		return publishGoPackage(set, publication)
	case packageCargo:
		return publishCargoPackage(set, publication)
	case packageNPM:
		return publishNPMPackage(set, publication)
	case packagePyPI:
		return publishPyPIPackage(set, publication)
	case packageMaven:
		return publishMavenPackage(set, publication)
	case packageGradle:
		return publishGradlePackage(set, publication)
	case packageRebar3:
		return publishRebar3Package(set, publication)
	case packageGleam:
		return publishGleamPackage(set, publication)
	case packageSwift:
		return publishSwiftPackage(set, publication)
	case packageNuGet:
		return publishNuGetPackage(set, publication)
	default:
		return fmt.Errorf("unsupported package kind %q", publication.kind)
	}
}

// confirm checks that the registry serves the version just published, for registries
// whose publish commands report success for versions they don't serve yet. It returns
// the staged release that hex.pm holds for approval instead. A version that npmjs.com
// does not serve yet is recorded in the publication.
func (publication *packagePublication) confirm(set *packagePublicationSet) (*hexPMStagedRelease, error) {
	switch publication.registry {
	case registryHexPM:
		return confirmHexPMRelease(set.cfg.hexPMToken, publication.name, publication.version)
	case registryNPMJS:
		return nil, confirmNPMJSVersion(set, publication)
	default:
		return nil, nil
	}
}

// awaitApproval waits until hex.pm serves the publication, which it holds as a staged
// release, for at most HEXPM_STAGED_TIMEOUT after it was staged. It returns why the
// publication is still not served, so its dependents are skipped.
func (publication *packagePublication) awaitApproval(cfg config) error {
	if publication.staged == nil {
		return nil
	}
	if publication.approvalErr != nil {
		return publication.approvalErr
	}
	name, version := publication.name, publication.version
	if cfg.hexPMStagedTimeout <= 0 {
		return fmt.Errorf("%s@%s waits for approval on hex.pm at %s", name, version, publication.staged.approvalURL())
	}
	item("%s@%s on hex.pm", name, version)
	status("approve it at %s; waiting until %s", publication.staged.approvalURL(), publication.approvalDeadline.Format(time.RFC3339))
	if err := waitForHexPMApproval(cfg.hexPMToken, name, version, publication.staged, publication.approvalDeadline); err != nil {
		publication.approvalErr = err
		return err
	}
	publication.staged = nil
	return nil
}

// selectPackageTargets returns the registries to publish to and the package kinds to
// discover for each. The git host's registry, when enabled, is always first.
func selectPackageTargets(cfg config, provider releaseProvider) ([]packageTarget, bool, error) {
	kinds, explicit, err := selectPackageKinds(cfg, provider)
	if err != nil {
		return nil, false, err
	}
	var targets []packageTarget
	if len(kinds) > 0 {
		targets = append(targets, packageTarget{registry: registryHost, kinds: kinds})
	} else {
		explicit = false
	}
	return append(targets, publicPackageTargets(cfg)...), explicit, nil
}

// publicRegistries are the public registries and the package kinds published to each.
var publicRegistries = []packageTarget{
	{registry: registryCratesIO, kinds: []packageKind{packageCargo}},
	{registry: registryNPMJS, kinds: []packageKind{packageNPM}},
	{registry: registryPyPI, kinds: []packageKind{packagePyPI}},
	{registry: registryMavenCentral, kinds: []packageKind{packageGradle, packageMaven}},
	{registry: registryPkgGoDev, kinds: []packageKind{packageGo}},
	{registry: registryHexPM, kinds: []packageKind{packageGleam, packageRebar3}},
	{registry: registryNuGetOrg, kinds: []packageKind{packageNuGet}},
}

// publicPackageTargets returns the public registries enabled by their tokens, by
// trusted publishing, or for pkg.go.dev, which needs no credentials, by PKG_GO_DEV_PUBLISHING.
func publicPackageTargets(cfg config) []packageTarget {
	var targets []packageTarget
	for _, target := range publicRegistries {
		if publicRegistryEnabled(cfg, target.registry) {
			targets = append(targets, target)
		}
	}
	return targets
}

func publicRegistryEnabled(cfg config, registry packageRegistry) bool {
	switch registry {
	case registryCratesIO:
		return cfg.cratesIOToken != ""
	case registryNPMJS:
		return cfg.npmjsToken != "" || cfg.npmjsTrustedPublishing
	case registryPyPI:
		return cfg.pypiToken != "" || cfg.pypiTrustedPublishing
	case registryMavenCentral:
		return cfg.mavenCentralToken != ""
	case registryPkgGoDev:
		return cfg.pkgGoDevPublishing
	case registryHexPM:
		return cfg.hexPMToken != ""
	case registryNuGetOrg:
		return cfg.nuGetToken != "" || cfg.nuGetTrustedPublishing
	default:
		return false
	}
}

// selectPackageKinds returns the package kinds to discover. The deprecated
// PUBLISH_PACKAGES selects them explicitly; otherwise every kind the provider
// supports is discovered when PACKAGE_REGISTRY_TOKEN is set.
func selectPackageKinds(cfg config, provider releaseProvider) ([]packageKind, bool, error) {
	if strings.TrimSpace(cfg.publishPackages) != "" {
		warn("PUBLISH_PACKAGES is deprecated; discovered packages are published when PACKAGE_REGISTRY_TOKEN is set")
		kinds, err := parsePackageKinds(cfg.publishPackages)
		return kinds, true, err
	}
	if cfg.packageRegistryToken == "" {
		return nil, false, nil
	}
	return supportedPackageKinds(provider), false, nil
}

func supportedPackageKinds(provider releaseProvider) []packageKind {
	switch provider {
	case releaseForgejo, releaseGitea:
		return []packageKind{packageCargo, packageGo, packageGradle, packageMaven, packageNPM, packageNuGet, packagePyPI, packageSwift}
	case releaseGitHub:
		return []packageKind{packageGradle, packageMaven, packageNPM, packageNuGet}
	default:
		return nil
	}
}

func parsePackageKinds(value string) ([]packageKind, error) {
	fields := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
	seen := map[packageKind]bool{}
	kinds := make([]packageKind, 0, len(fields))
	for _, field := range fields {
		kind := packageKind(field)
		switch kind {
		case packageGo, packageCargo, packageNPM, packagePyPI, packageMaven, packageGradle:
		default:
			return nil, fmt.Errorf("unsupported package kind %q in PUBLISH_PACKAGES; supported kinds are cargo, go, gradle, maven, npm, and pypi", field)
		}
		if !seen[kind] {
			seen[kind] = true
			kinds = append(kinds, kind)
		}
	}
	slices.Sort(kinds)
	return kinds, nil
}

func validatePackageRegistryConfig(cfg config, provider releaseProvider, kinds []packageKind) error {
	if cfg.packageRegistryOwner == "" {
		return fmt.Errorf("PACKAGE_REGISTRY_OWNER is required to publish packages")
	}
	if strings.TrimSpace(cfg.packageRegistryOwner) != cfg.packageRegistryOwner || cfg.packageRegistryOwner == "." || cfg.packageRegistryOwner == ".." || strings.ContainsAny(cfg.packageRegistryOwner, "/\\?#") {
		return fmt.Errorf("PACKAGE_REGISTRY_OWNER must be a single owner or namespace name")
	}
	if cfg.packageRegistryURL == "" {
		return fmt.Errorf("PACKAGE_REGISTRY_URL is required to publish packages")
	}
	parsed, err := url.Parse(cfg.packageRegistryURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("PACKAGE_REGISTRY_URL must be an HTTP(S) URL without credentials, query, or fragment")
	}
	if !cfg.dryRun && cfg.packageRegistryToken == "" {
		return fmt.Errorf("PACKAGE_REGISTRY_TOKEN is required to publish packages")
	}

	for _, kind := range kinds {
		switch provider {
		case releaseForgejo, releaseGitea:
			if !cfg.dryRun && kind == packagePyPI && cfg.packageRegistryUsername == "" {
				return fmt.Errorf("PACKAGE_REGISTRY_USERNAME is required to publish PyPI packages to %s", provider)
			}
		case releaseGitHub:
			switch kind {
			case packageNPM, packageMaven, packageGradle, packageNuGet:
			default:
				return fmt.Errorf("GitHub package publishing supports gradle, maven, npm, and nuget only, not %s", kind)
			}
		default:
			return fmt.Errorf("package publishing is not supported for release provider %q", provider)
		}
	}
	return nil
}

func validatePublicRegistryConfig(cfg config, registry packageRegistry) error {
	switch registry {
	case registryNPMJS:
		return validateTrustedPublishing(cfg, cfg.npmjsTrustedPublishing, cfg.npmjsToken, "NPMJS")
	case registryPyPI:
		return validateTrustedPublishing(cfg, cfg.pypiTrustedPublishing, cfg.pypiToken, "PYPI")
	case registryNuGetOrg:
		if cfg.nuGetTrustedPublishing && !cfg.dryRun && cfg.nuGetUsername == "" {
			return fmt.Errorf("NUGET_USERNAME is required for trusted publishing to nuget.org")
		}
		return validateTrustedPublishing(cfg, cfg.nuGetTrustedPublishing, cfg.nuGetToken, "NUGET")
	}
	if registry != registryMavenCentral {
		return nil
	}
	if !cfg.dryRun && cfg.mavenCentralUsername == "" {
		return fmt.Errorf("MAVEN_CENTRAL_USERNAME is required to publish to Maven Central")
	}
	// Bundles are signed during preflight, so a dry run needs the key too.
	if strings.TrimSpace(cfg.mavenCentralSigningKey) == "" {
		return fmt.Errorf("MAVEN_CENTRAL_SIGNING_KEY is required to publish to Maven Central")
	}
	return nil
}

// validateTrustedPublishing checks that a registry uses either its token or trusted
// publishing, and that trusted publishing can request an OIDC ID token from Actions.
func validateTrustedPublishing(cfg config, trusted bool, token string, prefix string) error {
	if !trusted {
		return nil
	}
	if token != "" {
		return fmt.Errorf("%s_TOKEN and %s_TRUSTED_PUBLISHING cannot both be set", prefix, prefix)
	}
	if !cfg.dryRun && (os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL") == "" || os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN") == "") {
		return fmt.Errorf("%s_TRUSTED_PUBLISHING requires an OIDC ID token; grant the workflow the id-token: write permission", prefix)
	}
	return nil
}

func (set *packagePublicationSet) registryURL(kind packageKind) string {
	base := strings.TrimRight(set.cfg.packageRegistryURL, "/")
	if set.provider == releaseGitHub {
		switch kind {
		case packageNPM:
			if base == "" {
				base = "https://npm.pkg.github.com"
			}
			return base + "/"
		case packageMaven, packageGradle:
			explicitURL := os.Getenv("PACKAGE_REGISTRY_URL") != ""
			if explicitURL && base != "" && base != "https://npm.pkg.github.com" {
				return base + "/"
			}
			if explicitURL && base != "" && strings.Contains(base, "maven.pkg.github.com") {
				return base + "/"
			}
			owner := set.cfg.packageRegistryOwner
			repo := ""
			if set.cfg.gitRepository != "" {
				if repository, err := parseRepository(set.cfg.gitRepository); err == nil {
					repo = repository.name
				}
			}
			if repo != "" {
				return fmt.Sprintf("https://maven.pkg.github.com/%s/%s/", url.PathEscape(owner), url.PathEscape(repo))
			}
			return fmt.Sprintf("https://maven.pkg.github.com/%s/", url.PathEscape(owner))
		case packageNuGet:
			// The default, or an override for another kind, is not a NuGet registry.
			if base != "" && !strings.Contains(base, "npm.pkg.github.com") && !strings.Contains(base, "maven.pkg.github.com") {
				return base + "/"
			}
			return fmt.Sprintf("https://nuget.pkg.github.com/%s/", url.PathEscape(set.cfg.packageRegistryOwner))
		}
		return base + "/"
	}
	registryKind := kind
	if kind == packageGradle {
		registryKind = packageMaven
	}
	return fmt.Sprintf("%s/api/packages/%s/%s/", base, url.PathEscape(set.cfg.packageRegistryOwner), url.PathEscape(string(registryKind)))
}

func packageRegistryDisplayURL(value string) string {
	if value == "" {
		return "<none>"
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "<invalid>"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func copyWritableTree(source string, destination string) error {
	stat, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !stat.IsDir() {
		return fmt.Errorf("source is not a directory")
	}
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}

	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		target := filepath.Join(destination, relative)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.Type()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case entry.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case info.Mode().IsRegular():
			if err := copyWritableFile(path, target, info.Mode().Perm()|0o600); err != nil {
				return err
			}
			return nil
		default:
			return nil
		}
	})
}

func copyWritableFile(source string, destination string, mode fs.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
