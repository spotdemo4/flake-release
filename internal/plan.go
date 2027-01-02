package flakerelease

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/fatih/color"
	"golang.org/x/term"
)

// planNode is a line of the release plan and the lines nested under it.
type planNode struct {
	label string
	// note is what the destination already has of what label names.
	note string
	// blocked is why what label names can't be released.
	blocked  string
	children []planNode
}

// uncheckedNote is the note of a version that its registry could not be asked about.
const uncheckedNote = "can't check whether it is already published"

// missingVariables describes the environment variables that something can't be released
// without, or returns "" when there are none.
func missingVariables(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return "missing " + strings.Join(names, ", ")
}

// isTerminal reports whether file is a terminal.
func isTerminal(file *os.File) bool {
	return term.IsTerminal(int(file.Fd()))
}

// asksForConfirmation reports whether the run asks someone to confirm the release, which
// it does when standard input is a terminal. Some CI runners give jobs a terminal that no
// one answers, so CI is never asked. The question is written to standard error, so when
// that is redirected, the run fails rather than wait for an answer to a hidden question
// or publish without asking it.
func asksForConfirmation(cfg config, stdinTerminal bool, stderrTerminal bool) (bool, error) {
	if cfg.dryRun || !stdinTerminal || os.Getenv("CI") != "" || inActions() {
		return false, nil
	}
	if !stderrTerminal {
		return false, errors.New("cannot ask for confirmation because standard error is redirected; redirect standard input too, such as from /dev/null, to release without asking")
	}
	return true, nil
}

// confirmReleases prints what the run releases and where, then reports whether to
// proceed, which it only asks when ask is set. A dry run publishes nothing, so it
// proceeds without asking, and so does a run whose releases all failed to be prepared.
func confirmReleases(cfg config, provider releaseProvider, retain int, prepared []preparedRelease, packageSource func(string) (nixSource, error), ask bool, input io.Reader) (bool, error) {
	// Planning logs the registry lookups it makes, so it finishes before the plan is printed.
	section("Checking for existing versions")
	releases := make([]planNode, 0, len(prepared))
	dependencies := releaseDependencies(prepared)
	failed := unpreparedReleases(prepared, dependencies)
	for index, ready := range prepared {
		if ready.err != nil {
			releases = append(releases, planNode{label: ready.name(), blocked: "failed"})
			continue
		}
		if failed[index] {
			releases = append(releases, planNode{label: ready.name(), blocked: "skipped because " + failedDependencies(prepared, dependencies[index], failed)})
			continue
		}
		item("%s", ready.tag.full)
		releases = append(releases, planRelease(cfg, provider, retain, ready, packageSource))
	}
	section("Release plan")
	for _, release := range releases {
		printPlanNode(release, "", "")
	}
	if cfg.dryRun || !slices.Contains(failed, false) {
		return true, nil
	}
	// Everything else is published only once the release exists.
	if missing := missingReleaseVariables(cfg, provider); len(missing) > 0 {
		return false, fmt.Errorf("cannot create releases without %s", strings.Join(missing, ", "))
	}
	if !ask {
		return true, nil
	}
	info("")
	return confirmOrInterrupt("Would you like to proceed?", input)
}

// confirmOrInterrupt asks a yes/no question, treating an interrupt as no so that the
// run still removes its temporary files, which can hold registry credentials.
func confirmOrInterrupt(question string, input io.Reader) (bool, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	type answer struct {
		yes bool
		err error
	}
	answers := make(chan answer, 1)
	go func() {
		yes, err := confirm(question, input)
		answers <- answer{yes, err}
	}()
	select {
	case answer := <-answers:
		return answer.yes, answer.err
	case <-ctx.Done():
		info("")
		return false, nil
	}
}

// confirm asks a yes/no question, treating an empty answer or the end of input as no.
func confirm(question string, input io.Reader) (bool, error) {
	reader := bufio.NewReader(input)
	for {
		_, _ = fmt.Fprintf(color.Error, "%s [y/N] ", question)
		line, err := reader.ReadString('\n')
		if err != nil {
			info("")
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			return false, fmt.Errorf("reading confirmation: %w", err)
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, nil
		case "", "n", "no":
			return false, nil
		}
		info("Please answer y or n.")
	}
}

// printPlanNode prints node as a tree, in red when it is blocked.
func printPlanNode(node planNode, connector string, indent string) {
	label := node.label
	switch {
	case node.blocked != "":
		label = errorColor.Sprintf("%s (%s)", label, node.blocked)
	case node.note != "":
		label += dim(" (" + node.note + ")")
	case connector == "":
		label = bold(label)
	}
	info("%s%s", connector, label)
	for index, child := range node.children {
		if index == len(node.children)-1 {
			printPlanNode(child, indent+"`-- ", indent+"    ")
		} else {
			printPlanNode(child, indent+"|-- ", indent+"|   ")
		}
	}
}

// planRelease describes what a prepared release publishes, what registries already have
// of it, and what it could publish if more environment variables were set. Its lookups
// are only for display: each release looks its versions up again just before it
// publishes, since they may have been published or approved by then.
func planRelease(cfg config, provider releaseProvider, retain int, ready preparedRelease, packageSource func(string) (nixSource, error)) planNode {
	destination := releaseProviderName(provider)
	if cfg.gitRepository != "" {
		destination = strings.TrimRight(firstNonEmpty(cfg.gitServerURL, "https://github.com"), "/") + "/" + cfg.gitRepository
	}
	release := planNode{
		label:   ready.tag.full + " to " + destination,
		blocked: missingVariables(missingReleaseVariables(cfg, provider)),
	}
	if ready.changelogOnly {
		release.children = append(release.children, planNode{label: "changelog only"})
	}
	unconfigured := planUnconfiguredPackages(cfg, provider, ready.packages, packageSource)
	for _, plan := range ready.packages {
		node := planNode{label: plan.pkg}
		if value := platformDisplay(plan.platform); value != "" {
			node.label += " (" + value + ")"
		}
		node.children = append(node.children, planArtifact(cfg, ready, plan))
		for _, publication := range ready.publicationList() {
			// A source shared by several flake packages is published once.
			if len(publication.nixPackages) > 0 && publication.nixPackages[0].pkg == plan.pkg {
				node.children = append(node.children, planPublication(cfg, provider, ready, publication))
			}
		}
		node.children = append(node.children, unconfigured[plan.pkg]...)
		release.children = append(release.children, node)
	}
	switch {
	case retain == 1:
		release.children = append(release.children, planNode{label: "delete artifacts of older releases"})
	case retain > 1:
		release.children = append(release.children, planNode{label: fmt.Sprintf("delete artifacts of older releases, keeping %d releases including this one", retain)})
	}
	return release
}

// planArtifact describes the container image or release asset of a flake package.
func planArtifact(cfg config, ready preparedRelease, plan releasePackagePlan) planNode {
	switch {
	case releaseImageCandidate(plan, ready.tag):
		// An image whose package version matches the release tag is still only published
		// when its image tag does.
		if !imageTagMatchesReleaseTag(plan.imageTag, ready.tag) {
			return planNode{label: "no release artifact"}
		}
		node := planNode{label: "container image to " + dockerImageName(cfg.containerRegistry, ready.imageRepository, ready.tag.version)}
		var missing []string
		if cfg.containerRegistryUsername == "" {
			missing = append(missing, "CONTAINER_REGISTRY_USERNAME")
		}
		if cfg.containerRegistryPassword == "" {
			missing = append(missing, "CONTAINER_REGISTRY_PASSWORD")
		}
		node.blocked = missingVariables(missing)
		if node.blocked != "" || plan.platform.Arch == "" {
			return node
		}
		tag := plan.imageTag + "-" + plan.platform.Arch
		exists, err := lookupImage(cfg, ready.imageRepository, tag)
		switch {
		case err != nil:
			node.note = uncheckedNote
			status("can't check whether the image is already published: %v", err)
		case exists:
			node.note = "already published"
		}
		return node
	case plan.pname == "" || !packageVersionMatchesReleaseTag(plan.version, ready.tag):
		return planNode{label: "no release artifact"}
	default:
		return planNode{label: "release artifact"}
	}
}

func planPublication(cfg config, provider releaseProvider, ready preparedRelease, publication packagePublication) planNode {
	// Some packages only know their identity once verification builds them, but may have
	// a name that was read early to order releases.
	publication.name = firstNonEmpty(publication.name, publication.manifestName)
	publication.version = firstNonEmpty(publication.version, ready.tag.version)
	label := string(publication.kind) + " package"
	if publication.name != "" {
		label += " " + ready.publications.releaseLink(publication).text
	}
	node := planNode{
		label:   label + " to " + planRegistry(cfg, provider, publication.registry, publication.kind),
		blocked: missingVariables(missingRegistryVariables(cfg, publication.registry)),
	}
	if node.blocked != "" || publication.name == "" {
		return node
	}
	existing, err := publication.lookup(ready.publications)
	switch staged := existing.staged; {
	case err != nil:
		node.note = uncheckedNote
		status("can't check whether %s already has %s@%s: %v", packageRegistryName(publication.registry, provider), publication.name, publication.version, err)
	case existing.served:
		node.note = "already published"
	case staged != nil && staged.err(publication.name, publication.version) != nil:
		node.blocked = "staged release " + staged.Status
	case staged != nil && staged.Status == "approved":
		node.note = "already published"
	case staged != nil:
		node.note = "already published, waiting for approval at " + staged.approvalURL()
	case existing.npm != nil && existing.npm.err(publication.name, publication.version) != nil:
		node.blocked = existing.npm.Status + " on npmjs.com"
	case existing.npm != nil && existing.npm.Status == npmStatusStaged:
		node.note = "already published, waiting for approval on npmjs.com"
	case existing.npm != nil:
		node.note = "already published, still being validated"
	case len(existing.remaining) > 0 || len(existing.missingPublications) > 0 || existing.partlyServed:
		node.note = "partly published"
	}
	return node
}

func planRegistry(cfg config, provider releaseProvider, registry packageRegistry, kind packageKind) string {
	name := packageRegistryName(registry, provider)
	if registry == registryHost {
		set := packagePublicationSet{cfg: cfg, provider: provider}
		name += " at " + packageRegistryDisplayURL(set.registryURL(kind))
	}
	return name
}

// planUnconfiguredPackages finds the package manifests that would be published if their
// registry were enabled, by the flake package they are published from.
func planUnconfiguredPackages(cfg config, provider releaseProvider, packages []releasePackagePlan, packageSource func(string) (nixSource, error)) map[string][]planNode {
	targets := unconfiguredPackageTargets(cfg, provider)
	nodes := map[string][]planNode{}
	seen := map[string]bool{}
	for _, plan := range packages {
		src, err := packageSource(plan.pkg)
		if err != nil || src.root == "" {
			continue
		}
		source := filepath.Join(src.root, src.subdir)
		if seen[source] {
			continue
		}
		seen[source] = true
		for _, target := range targets {
			for _, kind := range target.kinds {
				manifest := findPackageManifest(source, kind)
				if manifest == "" || hexKindSkipReason(source, kind, target.kinds) != "" || manifestOptsOut(src.root, manifest, kind, target.registry) {
					continue
				}
				nodes[plan.pkg] = append(nodes[plan.pkg], planNode{
					label:   fmt.Sprintf("%s package to %s", kind, planRegistry(cfg, provider, target.registry, kind)),
					blocked: missingVariables(missingRegistryVariables(cfg, target.registry)),
				})
			}
		}
	}
	return nodes
}

// unconfiguredPackageTargets returns the registries that aren't enabled, and the package
// kinds that could be published to each.
func unconfiguredPackageTargets(cfg config, provider releaseProvider) []packageTarget {
	var targets []packageTarget
	if cfg.packageRegistryToken == "" && strings.TrimSpace(cfg.publishPackages) == "" {
		targets = append(targets, packageTarget{registry: registryHost, kinds: supportedPackageKinds(provider)})
	}
	for _, target := range publicRegistries {
		if !publicRegistryEnabled(cfg, target.registry) {
			targets = append(targets, target)
		}
	}
	return targets
}

// missingReleaseVariables returns the unset environment variables without which no
// release can be created.
func missingReleaseVariables(cfg config, provider releaseProvider) []string {
	var missing []string
	if cfg.gitRepository == "" {
		missing = append(missing, "GIT_REPOSITORY")
	}
	if cfg.gitServerURL == "" && provider != releaseGitHub {
		missing = append(missing, "GIT_SERVER_URL")
	}
	if cfg.gitToken == "" {
		missing = append(missing, "GIT_TOKEN")
	}
	return missing
}

// missingRegistryVariables returns the unset environment variables without which nothing
// can be published to registry.
func missingRegistryVariables(cfg config, registry packageRegistry) []string {
	if registry == registryMavenCentral {
		var missing []string
		if cfg.mavenCentralUsername == "" {
			missing = append(missing, "MAVEN_CENTRAL_USERNAME")
		}
		if cfg.mavenCentralToken == "" {
			missing = append(missing, "MAVEN_CENTRAL_TOKEN")
		}
		if strings.TrimSpace(cfg.mavenCentralSigningKey) == "" {
			missing = append(missing, "MAVEN_CENTRAL_SIGNING_KEY")
		}
		return missing
	}
	if registry == registryHost {
		if cfg.packageRegistryToken == "" {
			return []string{"PACKAGE_REGISTRY_TOKEN"}
		}
		return nil
	}
	if publicRegistryEnabled(cfg, registry) {
		if registry == registryNuGetOrg && cfg.nuGetTrustedPublishing && cfg.nuGetUsername == "" {
			return []string{"NUGET_USERNAME"}
		}
		return nil
	}
	return []string{map[packageRegistry]string{
		registryCratesIO: "CRATES_IO_TOKEN",
		registryNPMJS:    "NPMJS_TOKEN or NPMJS_TRUSTED_PUBLISHING",
		registryPyPI:     "PYPI_TOKEN or PYPI_TRUSTED_PUBLISHING",
		registryPkgGoDev: "PKG_GO_DEV_PUBLISHING",
		registryHexPM:    "HEXPM_TOKEN",
		registryNuGetOrg: "NUGET_TOKEN or NUGET_TRUSTED_PUBLISHING",
	}[registry]}
}

// manifestOptsOut reports whether a manifest in the source at root opts out of publishing
// to registry. Unlike preflight, it only reads the manifest, without any package tools.
// A manifest that can't be read doesn't opt out.
func manifestOptsOut(root string, manifest string, kind packageKind, registry packageRegistry) bool {
	switch kind {
	case packageNPM:
		data, err := os.ReadFile(manifest)
		if err != nil {
			return false
		}
		var document npmPackageDocument
		return json.Unmarshal(data, &document) == nil && document.Private
	case packageCargo:
		registryName := cargoRegistryName
		if registry == registryCratesIO {
			registryName = cratesIORegistryName
		}
		return cargoManifestOptsOut(root, manifest, registryName)
	case packagePyPI:
		var document struct {
			Project struct {
				Classifiers []string `toml:"classifiers"`
			} `toml:"project"`
		}
		if registry != registryPyPI || filepath.Ext(manifest) != ".toml" {
			return false
		}
		_, err := toml.DecodeFile(manifest, &document)
		return err == nil && slices.Contains(document.Project.Classifiers, pyPIPrivateClassifier)
	case packageNuGet:
		projects := nuGetProjects(filepath.Dir(manifest))
		return !isNuGetPackage(manifest) && !slices.ContainsFunc(projects, func(project string) bool { return !nuGetProjectOptsOut(project) })
	default:
		return false
	}
}

type cargoManifestDocument struct {
	Package *struct {
		Publish any `toml:"publish"`
	} `toml:"package"`
	Workspace *struct {
		Package struct {
			Publish any `toml:"publish"`
		} `toml:"package"`
	} `toml:"workspace"`
}

// cargoManifestOptsOut reports whether a Cargo.toml defines no package, or has a publish
// field, possibly inherited from its workspace, that excludes registryName.
func cargoManifestOptsOut(root string, manifest string, registryName string) bool {
	var document cargoManifestDocument
	if _, err := toml.DecodeFile(manifest, &document); err != nil {
		return false
	}
	if document.Package == nil {
		return true
	}
	publish := document.Package.Publish
	if _, inherited := publish.(map[string]any); inherited {
		publish = cargoWorkspacePublish(root, filepath.Dir(manifest))
	}
	switch publish := publish.(type) {
	case bool:
		return !publish
	case []any:
		return !slices.Contains(publish, any(registryName))
	default:
		return false
	}
}

// cargoWorkspacePublish returns the publish field that the workspace containing dir
// shares with its packages, looking no further up than root.
func cargoWorkspacePublish(root string, dir string) any {
	for {
		var document cargoManifestDocument
		if _, err := toml.DecodeFile(filepath.Join(dir, packageManifests[packageCargo]), &document); err == nil && document.Workspace != nil {
			return document.Workspace.Package.Publish
		}
		parent := filepath.Dir(dir)
		if dir == root || parent == dir {
			return nil
		}
		dir = parent
	}
}
