package flakerelease

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// hostPackage is a package as Forgejo and Gitea identify it in their web UI and API.
type hostPackage struct {
	kind    string
	name    string
	version string
	// optional is set when the package may not exist.
	optional bool
}

// errHostPackageNotListed is returned for a package that the host's API does not have.
var errHostPackageNotListed = errors.New("the registry's API does not list it")

// newHostPackage returns the package that Forgejo and Gitea store a publication of kind as.
func newHostPackage(kind packageKind, name string, version string) hostPackage {
	switch kind {
	case packagePyPI:
		name = normalizePyPIName(name)
	case packageNuGet:
		version = normalizeNuGetVersion(version)
	}
	return hostPackage{kind: string(packageEcosystem(kind)), name: name, version: version}
}

// linkRepository links the publication's packages in the Forgejo or Gitea registry to the
// repository they are released from, since those hosts link few kinds of packages on
// their own. A package that is already linked, to any repository, is left as it is. The
// packages are already published by then, so a failure only warns.
func (set *packagePublicationSet) linkRepository(publication *packagePublication) {
	if publication.registry != registryHost || (set.provider != releaseForgejo && set.provider != releaseGitea) {
		return
	}
	repo, err := parseRepository(set.cfg.gitRepository)
	if err != nil {
		return
	}
	// A package can only be linked to a repository of its owner on the same server.
	if !strings.EqualFold(repo.owner, set.cfg.packageRegistryOwner) || !strings.EqualFold(strings.TrimRight(set.cfg.packageRegistryURL, "/"), strings.TrimRight(set.cfg.gitServerURL, "/")) {
		status("not linking it to %s, which has another owner or server", set.cfg.gitRepository)
		return
	}
	if set.cfg.dryRun {
		status("dry run: skipping linking it to %s", set.cfg.gitRepository)
		return
	}
	packages, err := set.hostPackages(publication)
	if err != nil {
		itemWarn("can't link it to %s: %v", set.cfg.gitRepository, err)
		return
	}
	for _, pkg := range packages {
		if err := set.linkHostPackage(pkg, repo); err != nil {
			itemWarn("%s is published, but can't be linked to %s: %v", pkg.name, set.cfg.gitRepository, err)
		}
	}
}

// hostPackages returns every package that the publication publishes to the git host's
// registry, as far as they are known: a Maven project's modules are not.
func (set *packagePublicationSet) hostPackages(publication *packagePublication) ([]hostPackage, error) {
	var packages []hostPackage
	switch publication.kind {
	case packageGradle:
		gradlePublications, err := set.listGradlePublications(publication)
		if err != nil {
			return nil, err
		}
		for _, gradle := range gradlePublications {
			packages = append(packages, newHostPackage(packageGradle, gradle.coordinates.name(), gradle.coordinates.version))
		}
		return packages, nil
	case packageNuGet:
		// A version that is already published isn't packed again.
		if len(publication.artifacts) == 0 {
			for _, name := range publication.runtimeNames {
				runtime := newHostPackage(packageNuGet, name, publication.version)
				runtime.optional = true
				packages = append(packages, runtime)
			}
		}
		// The last artifact is the publication's own package, after those of its runtimes.
		for _, artifact := range publication.artifacts[:max(len(publication.artifacts)-1, 0)] {
			runtime, err := readNuGetPackage(artifact)
			if err != nil {
				return nil, err
			}
			packages = append(packages, newHostPackage(packageNuGet, runtime.id, runtime.version))
		}
	}
	pkg := newHostPackage(publication.kind, publication.name, publication.version)
	if !slices.Contains(packages, pkg) {
		packages = append(packages, pkg)
	}
	return packages, nil
}

// linkHostPackage links pkg to repo unless it is already linked to a repository, which
// the host refuses to replace.
func (set *packagePublicationSet) linkHostPackage(pkg hostPackage, repo repository) error {
	linked, err := set.linkedRepository(pkg)
	if pkg.optional && errors.Is(err, errHostPackageNotListed) {
		return nil
	}
	if err != nil {
		return err
	}
	if linked != "" {
		status("%s is already linked to %s", pkg.name, linked)
		return nil
	}
	status("linking %s to %s", pkg.name, set.cfg.gitRepository)
	endpoint := set.hostPackageEndpoint(pkg) + "/-/link/" + url.PathEscape(repo.name)
	if _, err := jsonRequest(http.MethodPost, tokenAuthScheme, set.cfg.packageRegistryToken, jsonAccept, endpoint, nil); err != nil {
		// another runner may have linked the package first
		if linked, lookupErr := set.linkedRepository(pkg); lookupErr == nil && linked != "" {
			status("%s is already linked to %s", pkg.name, linked)
			return nil
		}
		return err
	}
	return nil
}

// linkedRepository returns the full name of the repository that pkg is linked to, or ""
// when it has none.
func (set *packagePublicationSet) linkedRepository(pkg hostPackage) (string, error) {
	token := set.cfg.packageRegistryToken
	lookup := registryLookup{url: set.hostPackageEndpoint(pkg) + "/" + url.PathEscape(pkg.version), secrets: []string{token}}
	if token != "" {
		lookup.authorization = tokenAuthScheme + " " + token
	}
	body, found, err := lookup.find()
	if err != nil {
		return "", err
	}
	if !found {
		return "", errHostPackageNotListed
	}
	var response struct {
		Repository *struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", fmt.Errorf("parsing package: %w", err)
	}
	if response.Repository == nil {
		return "", nil
	}
	return response.Repository.FullName, nil
}

func (set *packagePublicationSet) hostPackageEndpoint(pkg hostPackage) string {
	return giteaAPIBase(set.cfg) + "/packages/" + url.PathEscape(set.cfg.packageRegistryOwner) + "/" + url.PathEscape(pkg.kind) + "/" + url.PathEscape(pkg.name)
}
