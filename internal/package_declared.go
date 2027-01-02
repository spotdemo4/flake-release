package flakerelease

import (
	"encoding/json"
	"encoding/xml"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// declaredPublications returns the packages that a group that can't be released would have
// published, as far as the manifests in its packages' sources say without any package
// tools, which may be what failed. They only have what the releases that depend on them are
// found by. It returns nil when there are none.
func declaredPublications(cfg config, provider releaseProvider, group releaseGroup, packageSource func(string) (nixSource, error)) *packagePublicationSet {
	targets, _, err := selectPackageTargets(cfg, provider)
	if err != nil || len(targets) == 0 {
		return nil
	}
	set := &packagePublicationSet{cfg: cfg, provider: provider, releaseTag: group.tag}
	seen := map[string]bool{}
	for _, plan := range group.packages {
		src, err := packageSource(plan.pkg)
		if err != nil || src.root == "" {
			// Images and some other packages have no source, but one that can't be evaluated
			// may have one that can't be either.
			if err != nil || plan.err != nil {
				warn("can't read the source of %s, so releases that depend on its packages aren't skipped", plan.pkg)
			}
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
				if manifest == "" || !ordersReleases(kind) || hexKindSkipReason(source, kind, target.kinds) != "" || manifestOptsOut(src.root, manifest, kind, target.registry) {
					continue
				}
				names := declaredPackageNames(cfg, manifest, kind)
				if len(names) == 0 {
					warn("can't read the name of the %s package at %s, so releases that depend on it aren't skipped", kind, source)
				}
				for _, name := range names {
					set.packages = append(set.packages, packagePublication{
						kind:         kind,
						registry:     target.registry,
						root:         src.root,
						source:       source,
						version:      firstNonEmpty(group.tag.version, plan.version),
						manifestName: name,
					})
				}
			}
		}
	}
	if len(set.packages) == 0 {
		return nil
	}
	return set
}

// ordersReleases reports whether the dependencies of packages of kind are read, so that
// their releases follow those they depend on.
func ordersReleases(kind packageKind) bool {
	switch kind {
	case packageCargo, packageGo, packageNPM, packageGleam, packageRebar3, packageSwift, packageNuGet:
		return true
	default:
		return false
	}
}

// declaredPackageNames returns the names that other manifests depend on the package of
// manifest by, or none when they can't be read. Only a source with several .NET projects,
// of which one can be packed, has more than one.
func declaredPackageNames(cfg config, manifest string, kind packageKind) []string {
	var name string
	switch kind {
	case packageCargo:
		var document struct {
			Package struct {
				Name string `toml:"name"`
			} `toml:"package"`
		}
		if _, err := toml.DecodeFile(manifest, &document); err == nil {
			name = document.Package.Name
		}
	case packageGleam:
		var document struct {
			Name string `toml:"name"`
		}
		if _, err := toml.DecodeFile(manifest, &document); err == nil {
			name = document.Name
		}
	case packageGo:
		if module, _, err := readGoModule(manifest); err == nil {
			name = module
		}
	case packageNPM:
		var document npmPackageDocument
		if data, err := os.ReadFile(manifest); err == nil && json.Unmarshal(data, &document) == nil {
			name = document.Name
		}
	case packageRebar3:
		name = rebar3PackageNameFromSource(filepath.Dir(manifest))
	case packageSwift:
		if data, err := os.ReadFile(manifest); err == nil {
			if declared, err := parseSwiftSource(string(data)).name(); err == nil {
				name = strings.ToLower(cfg.packageRegistryOwner + "." + declared)
			}
		}
	case packageNuGet:
		return declaredNuGetNames(manifest)
	}
	if name == "" {
		return nil
	}
	return []string{name}
}

// declaredNuGetNames returns the lowercase IDs of the prebuilt packages next to manifest
// when it is one, and otherwise of the projects next to it that may be packable.
func declaredNuGetNames(manifest string) []string {
	var names []string
	add := func(name string) {
		if name = strings.ToLower(name); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	dir := filepath.Dir(manifest)
	if isNuGetPackage(manifest) {
		for _, path := range matchingFiles(dir, nuGetPackagePattern) {
			if pkg, err := readNuGetPackage(path); err == nil {
				add(pkg.id)
			}
		}
		return names
	}
	for _, project := range nuGetProjects(dir) {
		if !nuGetProjectOptsOut(project) {
			add(declaredNuGetID(project))
		}
	}
	return names
}

// declaredNuGetID returns the package ID of a project, which defaults to its assembly
// name, and that to its file name. It doesn't evaluate the project, so a value with an
// MSBuild property is ignored, as are conditions and imported files.
func declaredNuGetID(path string) string {
	var project nuGetProject
	if data, err := os.ReadFile(path); err == nil {
		// A project that can't be parsed still has a file name.
		_ = xml.Unmarshal(data, &project)
	}
	var id, assembly string
	for _, group := range project.PropertyGroups {
		if value := strings.TrimSpace(group.PackageID); value != "" && !strings.Contains(value, "$(") {
			id = value
		}
		if value := strings.TrimSpace(group.AssemblyName); value != "" && !strings.Contains(value, "$(") {
			assembly = value
		}
	}
	return firstNonEmpty(id, assembly, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
}
