package flakerelease

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// nuGetPackagePattern matches the names of built packages, which a source can hold
	// instead of a project.
	nuGetPackagePattern = "*.nupkg"
	// nuGetSymbolsExtension is the extension of the symbol package next to a package.
	nuGetSymbolsExtension = ".snupkg"
	// nuGetLegacySymbolsSuffix ends the names of symbol packages in the legacy format,
	// which registries don't accept as symbols.
	nuGetLegacySymbolsSuffix = ".symbols.nupkg"
	// nuGetToolRIDPackageType is the package type of the packages that hold a .NET tool's
	// executables for one runtime each, which the tool's own package refers to.
	nuGetToolRIDPackageType = "DotnetToolRidPackage"
	// nuGetTokenAudience is the audience of the ID tokens that nuget.org exchanges.
	nuGetTokenAudience = "https://www.nuget.org"
)

// nuGetProjectPatterns match the names of the projects that dotnet pack builds packages of.
var nuGetProjectPatterns = []string{"*.csproj", "*.fsproj", "*.vbproj"}

// nuGetTestPackages are the lowercase IDs of packages that make the projects referencing
// them test projects, which aren't packable by default. They only do so once restored.
var nuGetTestPackages = []string{"microsoft.net.test.sdk", "mstest", "tunit", "xunit.v3"}

var (
	nuGetOrgIndexURL = "https://api.nuget.org/v3/index.json"
	nuGetOrgTokenURL = "https://www.nuget.org/api/v2/token"
	// nuGetOrgTimeout bounds how long a dependent waits for nuget.org to serve a version
	// after it was pushed. nuget.org validates and indexes versions first, which usually
	// takes less than 15 minutes.
	nuGetOrgTimeout      = 30 * time.Minute
	nuGetOrgPollInterval = 15 * time.Second
)

// nuGetPackage is what a .nupkg file's nuspec says about it.
type nuGetPackage struct {
	path         string
	id           string
	version      string
	types        []string
	dependencies []string
}

type nuGetNuspec struct {
	Metadata struct {
		ID           string `xml:"id"`
		Version      string `xml:"version"`
		PackageTypes []struct {
			Name string `xml:"name,attr"`
		} `xml:"packageTypes>packageType"`
		Dependencies struct {
			Direct []nuGetNuspecDependency `xml:"dependency"`
			Groups []struct {
				Dependencies []nuGetNuspecDependency `xml:"dependency"`
			} `xml:"group"`
		} `xml:"dependencies"`
	} `xml:"metadata"`
}

type nuGetNuspecDependency struct {
	ID string `xml:"id,attr"`
}

// nuGetEvaluation is the output of dotnet msbuild -getProperty and -getItem.
type nuGetEvaluation struct {
	Properties struct {
		PackageID        string `json:"PackageId"`
		PackageVersion   string `json:"PackageVersion"`
		IsPackable       string `json:"IsPackable"`
		TargetFrameworks string `json:"TargetFrameworks"`
		PackAsTool       string `json:"PackAsTool"`
		// ToolRuntimes takes precedence over Runtimes.
		ToolRuntimes string `json:"ToolPackageRuntimeIdentifiers"`
		Runtimes     string `json:"RuntimeIdentifiers"`
	} `json:"Properties"`
	Items struct {
		PackageReference []struct {
			Identity string `json:"Identity"`
		} `json:"PackageReference"`
		ProjectReference []struct {
			FullPath string `json:"FullPath"`
		} `json:"ProjectReference"`
	} `json:"Items"`
}

func isNuGetPackage(path string) bool {
	return filepath.Ext(path) == filepath.Ext(nuGetPackagePattern)
}

// normalizeNuGetVersion returns the version that identifies a package, which excludes
// build metadata and is case-insensitive.
func normalizeNuGetVersion(version string) string {
	version, _, _ = strings.Cut(version, "+")
	return strings.ToLower(version)
}

// nuGetProjects returns the paths of the projects directly in dir.
func nuGetProjects(dir string) []string {
	var projects []string
	for _, pattern := range nuGetProjectPatterns {
		projects = append(projects, matchingFiles(dir, pattern)...)
	}
	return projects
}

// preflightNuGetPackage reads the package's identity and dependencies by evaluating its
// project, which verification packs, or from the packages of a source that holds them
// prebuilt.
func preflightNuGetPackage(set *packagePublicationSet, publication *packagePublication) error {
	if isNuGetPackage(publication.manifest) {
		return preflightPrebuiltNuGetPackage(publication)
	}
	if err := set.commands.require("dotnet"); err != nil {
		return err
	}
	var evaluations []nuGetEvaluation
	var packable, unpackable []string
	for _, project := range nuGetProjects(publication.dir) {
		evaluated, err := evaluateNuGetFrameworks(set, publication, project)
		if err != nil {
			return err
		}
		canPack, err := nuGetProjectPackable(set, publication, project, evaluated)
		if err != nil {
			return err
		}
		if !canPack {
			unpackable = append(unpackable, filepath.Base(project))
			continue
		}
		packable = append(packable, filepath.Base(project))
		evaluations, publication.manifest = evaluated, project
	}
	switch {
	case len(packable) == 0:
		return fmt.Errorf("%s not packable: %w", strings.Join(unpackable, ", "), errPackageNotPublishable)
	case len(packable) > 1:
		return fmt.Errorf("found several packable projects, %s; only one can be published from a source root", strings.Join(packable, ", "))
	}
	id, version := evaluations[0].Properties.PackageID, evaluations[0].Properties.PackageVersion
	if id == "" || version == "" {
		return fmt.Errorf("%s has no PackageId or PackageVersion", packable[0])
	}
	if err := requireStrictPackageVersion(version); err != nil {
		return fmt.Errorf("nuget package: %w", err)
	}
	publication.name = id
	publication.version = version
	// Package IDs are case-insensitive.
	publication.manifestName = strings.ToLower(id)
	publication.runtimeNames = nuGetToolRuntimeNames(id, evaluations)
	return readNuGetDependencies(set, publication, evaluations)
}

// nuGetToolRuntimeNames returns the IDs that the .NET SDK gives the packages of a tool's
// runtimes, or none when the project isn't a tool. Not every one has to exist: SDKs
// before .NET 10 don't pack them, and some runtimes may only be for the tool's shims.
func nuGetToolRuntimeNames(id string, evaluations []nuGetEvaluation) []string {
	var names []string
	for _, evaluation := range evaluations {
		properties := evaluation.Properties
		if !strings.EqualFold(properties.PackAsTool, "true") {
			continue
		}
		for runtime := range strings.SplitSeq(firstNonEmpty(properties.ToolRuntimes, properties.Runtimes), ";") {
			name := id + "." + strings.TrimSpace(runtime)
			if strings.TrimSpace(runtime) != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// packable reports whether dotnet can pack the project. IsPackable is empty for projects
// that don't use the .NET SDK, which it can't.
func (evaluation nuGetEvaluation) packable() bool {
	return strings.EqualFold(evaluation.Properties.IsPackable, "true")
}

// nuGetProjectPackable reports whether an evaluated project will be packable once its
// packages are restored.
func nuGetProjectPackable(set *packagePublicationSet, publication *packagePublication, project string, evaluations []nuGetEvaluation) (bool, error) {
	for _, evaluation := range evaluations {
		for _, reference := range evaluation.Items.PackageReference {
			if slices.Contains(nuGetTestPackages, strings.ToLower(reference.Identity)) {
				// A project can still set IsPackable itself.
				restored, err := evaluateNuGetProject(set, publication, project, "", "IsTestProject=true")
				return restored.packable(), err
			}
		}
	}
	return evaluations[0].packable(), nil
}

// readNuGetDependencies reads the packages that packing the publication's project
// restores, which include those of the projects it references, directly or not. The
// packages of those projects are dependencies too, but are built from source. evaluations
// are those of the publication's project.
func readNuGetDependencies(set *packagePublicationSet, publication *packagePublication, evaluations []nuGetEvaluation) error {
	var packages, referenced []string
	projects := []string{publication.manifest}
	for index := 0; index < len(projects); index++ {
		if index > 0 {
			var err error
			evaluations, err = evaluateNuGetFrameworks(set, publication, projects[index])
			if err != nil {
				return fmt.Errorf("evaluating referenced project: %w", err)
			}
			if name := strings.ToLower(evaluations[0].Properties.PackageID); name != "" {
				referenced = append(referenced, name)
			}
		}
		for _, evaluation := range evaluations {
			for _, reference := range evaluation.Items.PackageReference {
				if name := strings.ToLower(reference.Identity); !slices.Contains(packages, name) {
					packages = append(packages, name)
				}
			}
			for _, reference := range evaluation.Items.ProjectReference {
				if !slices.Contains(projects, reference.FullPath) {
					projects = append(projects, reference.FullPath)
				}
			}
		}
	}

	publication.dependencies = packages
	publication.localDependencies = nil
	for _, name := range referenced {
		if !slices.Contains(publication.dependencies, name) {
			publication.dependencies = append(publication.dependencies, name)
			publication.localDependencies = append(publication.localDependencies, name)
		}
	}
	return nil
}

// evaluateNuGetFrameworks evaluates a project, and then again for each of its target
// frameworks when it has several, since references can be conditional on the framework,
// which is only set then.
func evaluateNuGetFrameworks(set *packagePublicationSet, publication *packagePublication, project string) ([]nuGetEvaluation, error) {
	evaluation, err := evaluateNuGetProject(set, publication, project, "")
	if err != nil {
		return nil, err
	}
	evaluations := []nuGetEvaluation{evaluation}
	for framework := range strings.SplitSeq(evaluation.Properties.TargetFrameworks, ";") {
		if framework = strings.TrimSpace(framework); framework == "" {
			continue
		}
		targeted, err := evaluateNuGetProject(set, publication, project, framework)
		if err != nil {
			return nil, err
		}
		evaluations = append(evaluations, targeted)
	}
	return evaluations, nil
}

func preflightPrebuiltNuGetPackage(publication *packagePublication) error {
	main, artifacts, err := selectNuGetPackages(publication.dir, "")
	if err != nil {
		return err
	}
	if err := requireStrictPackageVersion(main.version); err != nil {
		return fmt.Errorf("nuget package: %w", err)
	}
	status("publishing prebuilt packages: %d", len(artifacts))
	publication.name = main.id
	publication.version = main.version
	publication.manifestName = strings.ToLower(main.id)
	publication.dependencies = main.dependencies
	// Nothing is built, so the dependencies only order releases.
	publication.localDependencies = main.dependencies
	publication.artifacts = artifacts
	return nil
}

// evaluateNuGetProject evaluates a project without restoring or building it, for one of
// its target frameworks unless framework is empty. env adds default properties.
func evaluateNuGetProject(set *packagePublicationSet, publication *packagePublication, project string, framework string, env ...string) (nuGetEvaluation, error) {
	args := []string{
		"msbuild", project, "-nologo",
		"-property:Configuration=Release",
		"-getProperty:PackageId", "-getProperty:PackageVersion", "-getProperty:IsPackable", "-getProperty:TargetFrameworks",
		"-getProperty:PackAsTool", "-getProperty:ToolPackageRuntimeIdentifiers", "-getProperty:RuntimeIdentifiers",
		"-getItem:PackageReference", "-getItem:ProjectReference",
	}
	if framework != "" {
		args = append(args, "-property:TargetFramework="+framework)
	}
	output, err := set.commands.capture(commandOptions{name: "dotnet", args: args, dir: publication.dir, env: append(set.dotnetEnvironment(), env...)})
	if err != nil {
		return nuGetEvaluation{}, err
	}
	var evaluation nuGetEvaluation
	if err := json.Unmarshal([]byte(output), &evaluation); err != nil {
		return nuGetEvaluation{}, fmt.Errorf("parsing the evaluation of %s: %w", filepath.Base(project), err)
	}
	return evaluation, nil
}

// dotnetEnvironment returns the environment that dotnet evaluates and packs projects
// with. MSBuild reads variables as properties that projects override, so a project that
// sets no version, as when Nix passes it to the build, gets the release's. Setting the
// prefix and suffix rather than Version keeps a VersionPrefix that a project does set.
func (set *packagePublicationSet) dotnetEnvironment() []string {
	prefix, suffix, _ := strings.Cut(set.releaseTag.version, "-")
	return []string{
		"VersionPrefix=" + prefix,
		"VersionSuffix=" + suffix,
		"DOTNET_CLI_TELEMETRY_OPTOUT=1",
		"DOTNET_GENERATE_ASPNET_CERTIFICATE=false",
		"DOTNET_NOLOGO=1",
		// Build nodes would otherwise outlive the staged source for a while.
		"MSBUILDDISABLENODEREUSE=1",
	}
}

// verifyNuGetPackage packs the project, which restores its dependencies.
func verifyNuGetPackage(set *packagePublicationSet, publication *packagePublication) error {
	if isNuGetPackage(publication.manifest) {
		return nil
	}
	outputDir, err := os.MkdirTemp(set.temporaryDir, "nuget-")
	if err != nil {
		return err
	}
	if err := set.commands.run(commandOptions{
		name: "dotnet",
		// Projects that include symbols default to the legacy format.
		args: []string{"pack", publication.manifest, "--configuration", "Release", "--output", outputDir, "-property:SymbolPackageFormat=snupkg"},
		dir:  publication.dir,
		env:  set.dotnetEnvironment(),
	}); err != nil {
		return err
	}
	main, artifacts, err := selectNuGetPackages(outputDir, publication.name)
	if err != nil {
		return err
	}
	if normalizeNuGetVersion(main.version) != normalizeNuGetVersion(publication.version) {
		return fmt.Errorf("nuget package %s was packed with version %q; want %q", main.id, main.version, publication.version)
	}
	publication.artifacts = artifacts
	return nil
}

// selectNuGetPackages returns the package in dir with the given ID, or its only package
// when id is empty, and the packages to push for it in order. A .NET tool with a package
// for each runtime has those pushed first, so that a registry with the tool's own package
// has all of them. Packing can also produce the packages of referenced projects, which
// are ignored when id is set.
func selectNuGetPackages(dir string, id string) (nuGetPackage, []string, error) {
	var mains, runtimes []nuGetPackage
	for _, path := range matchingFiles(dir, nuGetPackagePattern) {
		if strings.HasSuffix(path, nuGetLegacySymbolsSuffix) {
			continue
		}
		pkg, err := readNuGetPackage(path)
		if err != nil {
			return nuGetPackage{}, nil, fmt.Errorf("reading nuget package %s: %w", filepath.Base(path), err)
		}
		switch {
		case slices.Contains(pkg.types, nuGetToolRIDPackageType):
			runtimes = append(runtimes, pkg)
		case id == "" || strings.EqualFold(pkg.id, id):
			mains = append(mains, pkg)
		}
	}
	if len(mains) != 1 {
		if id != "" {
			return nuGetPackage{}, nil, fmt.Errorf("packing produced %d packages of %s; want 1", len(mains), id)
		}
		var names []string
		for _, pkg := range mains {
			names = append(names, filepath.Base(pkg.path))
		}
		return nuGetPackage{}, nil, fmt.Errorf("found %d packages (%s) besides those of a .NET tool's runtimes; want 1", len(mains), strings.Join(names, ", "))
	}
	main := mains[0]
	var artifacts []string
	for _, pkg := range runtimes {
		if !strings.HasPrefix(strings.ToLower(pkg.id), strings.ToLower(main.id)+".") {
			if id != "" {
				continue
			}
			return nuGetPackage{}, nil, fmt.Errorf("%s holds a runtime of another .NET tool than %s", filepath.Base(pkg.path), main.id)
		}
		if normalizeNuGetVersion(pkg.version) != normalizeNuGetVersion(main.version) {
			return nuGetPackage{}, nil, fmt.Errorf("%s has version %q, but %s has version %q", filepath.Base(pkg.path), pkg.version, main.id, main.version)
		}
		artifacts = append(artifacts, pkg.path)
	}
	return main, append(artifacts, main.path), nil
}

// readNuGetPackage reads the nuspec at the root of a .nupkg file.
func readNuGetPackage(path string) (nuGetPackage, error) {
	archive, err := zip.OpenReader(path)
	if err != nil {
		return nuGetPackage{}, err
	}
	defer func() { _ = archive.Close() }()
	for _, file := range archive.File {
		if strings.Contains(file.Name, "/") || !strings.HasSuffix(strings.ToLower(file.Name), ".nuspec") {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			return nuGetPackage{}, err
		}
		data, err := io.ReadAll(reader)
		if err := errors.Join(err, reader.Close()); err != nil {
			return nuGetPackage{}, err
		}
		var nuspec nuGetNuspec
		if err := xml.Unmarshal(data, &nuspec); err != nil {
			return nuGetPackage{}, fmt.Errorf("parsing %s: %w", file.Name, err)
		}
		metadata := nuspec.Metadata
		pkg := nuGetPackage{path: path, id: strings.TrimSpace(metadata.ID), version: strings.TrimSpace(metadata.Version)}
		if pkg.id == "" || pkg.version == "" {
			return nuGetPackage{}, fmt.Errorf("%s has no id or version", file.Name)
		}
		for _, packageType := range metadata.PackageTypes {
			pkg.types = append(pkg.types, packageType.Name)
		}
		dependencies := metadata.Dependencies.Direct
		for _, group := range metadata.Dependencies.Groups {
			dependencies = append(dependencies, group.Dependencies...)
		}
		for _, dependency := range dependencies {
			if name := strings.ToLower(dependency.ID); !slices.Contains(pkg.dependencies, name) {
				pkg.dependencies = append(pkg.dependencies, name)
			}
		}
		return pkg, nil
	}
	return nuGetPackage{}, errors.New("package contains no nuspec")
}

// nuGetResources are the endpoints that a registry's service index lists.
type nuGetResources struct {
	// packages is the base URL of the versions of each package.
	packages string
	publish  string
	// symbols is empty when the registry doesn't accept symbol packages, as on GitHub.
	symbols string
}

// nuGetRegistry returns the service index of a registry, and the username and password
// for it. nuget.org has none, since it serves packages to anyone and only authenticates
// pushes, with an API key.
func (set *packagePublicationSet) nuGetRegistry(registry packageRegistry) (string, string, string) {
	if registry == registryNuGetOrg {
		return nuGetOrgIndexURL, "", ""
	}
	username := firstNonEmpty(set.cfg.packageRegistryUsername, set.cfg.packageRegistryOwner)
	return set.registryURL(packageNuGet) + "index.json", username, set.cfg.packageRegistryToken
}

// nuGetLookup returns a lookup of endpoint in registry, with its credentials.
func (set *packagePublicationSet) nuGetLookup(registry packageRegistry, endpoint string) registryLookup {
	_, username, token := set.nuGetRegistry(registry)
	lookup := registryLookup{url: endpoint, secrets: []string{token}}
	if token != "" {
		lookup.username, lookup.password = username, token
	}
	return lookup
}

// nuGetResources reads the endpoints of registry from its service index, once.
func (set *packagePublicationSet) nuGetResources(registry packageRegistry) (nuGetResources, error) {
	if resources, ok := set.nuGetIndexes[registry]; ok {
		return resources, nil
	}
	indexURL, _, _ := set.nuGetRegistry(registry)
	body, found, err := set.nuGetLookup(registry, indexURL).find()
	if err != nil {
		return nuGetResources{}, err
	}
	if !found {
		return nuGetResources{}, fmt.Errorf("found no nuget service index at %s", indexURL)
	}
	var index struct {
		Resources []struct {
			ID   string `json:"@id"`
			Type string `json:"@type"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(body, &index); err != nil {
		return nuGetResources{}, fmt.Errorf("parsing nuget service index: %w", err)
	}
	var resources nuGetResources
	for _, resource := range index.Resources {
		switch resource.Type {
		case "PackageBaseAddress/3.0.0":
			resources.packages = firstNonEmpty(resources.packages, resource.ID)
		case "PackagePublish/2.0.0":
			resources.publish = firstNonEmpty(resources.publish, resource.ID)
		case "SymbolPackagePublish/4.9.0":
			resources.symbols = firstNonEmpty(resources.symbols, resource.ID)
		}
	}
	if set.nuGetIndexes == nil {
		set.nuGetIndexes = map[packageRegistry]nuGetResources{}
	}
	set.nuGetIndexes[registry] = resources
	return resources, nil
}

// lookupNuGet looks the package version up in the package's versions in registry.
func lookupNuGet(set *packagePublicationSet, registry packageRegistry, id string, version string) (registryVersion, error) {
	resources, err := set.nuGetResources(registry)
	if err != nil {
		return registryVersion{}, err
	}
	if resources.packages == "" {
		return registryVersion{}, errors.New("its nuget service index lists no package versions")
	}
	endpoint := strings.TrimRight(resources.packages, "/") + "/" + url.PathEscape(strings.ToLower(id)) + "/index.json"
	body, found, err := set.nuGetLookup(registry, endpoint).find()
	if err != nil || !found {
		return registryVersion{}, err
	}
	var index struct {
		Versions []string `json:"versions"`
	}
	if err := json.Unmarshal(body, &index); err != nil {
		return registryVersion{}, fmt.Errorf("parsing nuget package versions: %w", err)
	}
	want := normalizeNuGetVersion(version)
	served := slices.ContainsFunc(index.Versions, func(have string) bool { return normalizeNuGetVersion(have) == want })
	return registryVersion{served: served}, nil
}

// publishNuGetPackage pushes the publication's packages, and the symbol package next to
// each when the registry accepts them. They are pushed over HTTP, since dotnet nuget
// push only takes an API key on its command line.
func publishNuGetPackage(set *packagePublicationSet, publication *packagePublication) error {
	if len(publication.artifacts) == 0 {
		return errors.New("nuget package was not prepared")
	}
	resources, err := set.nuGetResources(publication.registry)
	if err != nil {
		return err
	}
	if resources.publish == "" {
		return errors.New("its nuget service index lists no endpoint to push packages to")
	}
	_, username, password := set.nuGetRegistry(publication.registry)
	apiKey := password
	if publication.registry == registryNuGetOrg {
		apiKey = set.cfg.nuGetToken
		if set.cfg.nuGetTrustedPublishing {
			if apiKey, err = nuGetTrustedPublishingKey(set.cfg.nuGetUsername); err != nil {
				return err
			}
		}
	}
	push := func(endpoint string, path string) error {
		return pushNuGetFile(endpoint, path, username, password, apiKey)
	}

	for index, artifact := range publication.artifacts {
		// An earlier run may have pushed some of a tool's runtimes before failing.
		if index < len(publication.artifacts)-1 {
			runtime, err := readNuGetPackage(artifact)
			if err != nil {
				return err
			}
			if existing, err := lookupNuGet(set, publication.registry, runtime.id, runtime.version); err == nil && existing.served {
				status("%s is already published", runtime.id)
				continue
			}
		}
		if err := push(resources.publish, artifact); err != nil {
			return err
		}
		symbols := strings.TrimSuffix(artifact, filepath.Ext(artifact)) + nuGetSymbolsExtension
		if !isFile(symbols) {
			continue
		}
		if resources.symbols == "" {
			status("the registry doesn't accept symbol packages; skipping %s", filepath.Base(symbols))
			continue
		}
		// The package is already published by now, and can't be published again.
		if err := push(resources.symbols, symbols); err != nil {
			itemWarn("the package is published, but its symbol package is not: %v", err)
		}
	}
	if publication.registry == registryNuGetOrg {
		publication.indexingDeadline = time.Now().Add(nuGetOrgTimeout)
		status("nuget.org serves it once it is validated, usually within 15 minutes")
	}
	return nil
}

// pushNuGetFile pushes a package or symbol package. Its length is sent, rather than
// streaming it chunked, as NuGet's own client does.
func pushNuGetFile(endpoint string, path string, username string, password string, apiKey string) error {
	detail("PUT %s: %s", endpoint, filepath.Base(path))
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	var envelope bytes.Buffer
	form := multipart.NewWriter(&envelope)
	if _, err := form.CreateFormFile("package", filepath.Base(path)); err != nil {
		return err
	}
	header := envelope.Len()
	if err := form.Close(); err != nil {
		return err
	}
	_, err = httpRequest(httpRequestOptions{
		method:        http.MethodPut,
		url:           endpoint,
		username:      username,
		password:      password,
		nuGetAPIKey:   apiKey,
		accept:        "*/*",
		contentType:   form.FormDataContentType(),
		body:          io.MultiReader(bytes.NewReader(envelope.Bytes()[:header]), file, bytes.NewReader(envelope.Bytes()[header:])),
		contentLength: int64(envelope.Len()) + info.Size(),
	})
	return err
}

// nuGetTrustedPublishingKey exchanges the workflow's OIDC ID token for a short-lived
// nuget.org API key. username is the nuget.org user who created the trusted publishing
// policy.
func nuGetTrustedPublishingKey(username string) (string, error) {
	endpoint, err := url.Parse(os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"))
	if err != nil {
		return "", fmt.Errorf("parsing ACTIONS_ID_TOKEN_REQUEST_URL: %w", err)
	}
	query := endpoint.Query()
	query.Set("audience", nuGetTokenAudience)
	endpoint.RawQuery = query.Encode()
	response, err := jsonRequest(http.MethodGet, "Bearer", os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN"), jsonAccept, endpoint.String(), nil)
	if err != nil {
		return "", fmt.Errorf("requesting an ID token: %w", err)
	}
	var idToken struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(response, &idToken); err != nil {
		return "", fmt.Errorf("parsing the ID token response: %w", err)
	}
	if idToken.Value == "" {
		return "", errors.New("the ID token response has no token")
	}

	response, err = jsonRequest(http.MethodPost, "Bearer", idToken.Value, jsonAccept, nuGetOrgTokenURL, map[string]string{
		"username":  username,
		"tokenType": "ApiKey",
	})
	if err != nil {
		return "", fmt.Errorf("exchanging the ID token for a nuget.org API key; NUGET_USERNAME must be the user who created the trusted publishing policy: %w", err)
	}
	var key struct {
		APIKey string `json:"apiKey"`
	}
	if err := json.Unmarshal(response, &key); err != nil {
		return "", fmt.Errorf("parsing the nuget.org API key response: %w", err)
	}
	if key.APIKey == "" {
		return "", errors.New("the nuget.org API key response has no key")
	}
	return key.APIKey, nil
}

// awaitNuGetOrg waits until nuget.org serves the publication, which was just pushed to
// it, so that dependents can restore it.
func (publication *packagePublication) awaitNuGetOrg(set *packagePublicationSet) error {
	name, version := publication.name, publication.version
	item("%s@%s on nuget.org", name, version)
	status("waiting until %s for nuget.org to serve it", publication.indexingDeadline.Format(time.RFC3339))
	for {
		existing, err := lookupNuGet(set, publication.registry, name, version)
		if err == nil && existing.served {
			status("nuget.org serves it")
			publication.indexingDeadline = time.Time{}
			return nil
		}
		if !time.Now().Before(publication.indexingDeadline) {
			if err != nil {
				return fmt.Errorf("%s@%s can't be looked up on nuget.org: %w", name, version, err)
			}
			return fmt.Errorf("nuget.org does not serve %s@%s yet", name, version)
		}
		time.Sleep(nuGetOrgPollInterval)
	}
}

// nuGetProject is the part of a project file that says whether it can be packed, and as
// which package.
type nuGetProject struct {
	SDK            string `xml:"Sdk,attr"`
	PropertyGroups []struct {
		PackageID     string `xml:"PackageId"`
		AssemblyName  string `xml:"AssemblyName"`
		IsPackable    string `xml:"IsPackable"`
		IsTestProject string `xml:"IsTestProject"`
	} `xml:"PropertyGroup"`
	ItemGroups []struct {
		PackageReferences []struct {
			Include string `xml:"Include,attr"`
		} `xml:"PackageReference"`
	} `xml:"ItemGroup"`
}

// nuGetProjectOptsOut reports whether a project file sets IsPackable to false, or is a
// test, web or worker project, which aren't packable by default. It doesn't evaluate the
// project, so conditions and imported files are ignored.
func nuGetProjectOptsOut(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var project nuGetProject
	if xml.Unmarshal(data, &project) != nil {
		return false
	}
	packable := project.SDK != "Microsoft.NET.Sdk.Web" && project.SDK != "Microsoft.NET.Sdk.Worker"
	for _, group := range project.ItemGroups {
		for _, reference := range group.PackageReferences {
			if slices.Contains(nuGetTestPackages, strings.ToLower(reference.Include)) {
				packable = false
			}
		}
	}
	explicit := false
	for _, group := range project.PropertyGroups {
		switch value := strings.TrimSpace(group.IsPackable); {
		case value != "":
			packable, explicit = strings.EqualFold(value, "true"), true
		case !explicit && strings.EqualFold(strings.TrimSpace(group.IsTestProject), "true"):
			packable = false
		}
	}
	return !packable
}
