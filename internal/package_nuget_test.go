package flakerelease

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeTestNuGetPackage writes a .nupkg whose nuspec has the ID, version and metadata.
func writeTestNuGetPackage(t *testing.T, path string, id string, version string, metadata string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := zip.NewWriter(file)
	for name, contents := range map[string]string{
		"content/other.nuspec": "<package/>",
		// NuGet writes nuspecs with a byte order mark.
		id + ".nuspec": string(rune(0xFEFF)) + `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://schemas.microsoft.com/packaging/2013/05/nuspec.xsd">
  <metadata><id>` + id + `</id><version>` + version + `</version>` + metadata + `</metadata>
</package>`,
	} {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(writer.Close(), file.Close()); err != nil {
		t.Fatal(err)
	}
}

const testNuGetToolRuntime = `<packageTypes><packageType name="DotnetToolRidPackage"/></packageTypes>`

func nuGetTestSet(t *testing.T, tag string, commands packageCommandRunner) *packagePublicationSet {
	t.Helper()
	return &packagePublicationSet{
		cfg:          config{packageRegistryOwner: "owner", packageRegistryURL: "https://git.example", packageRegistryToken: "secret"},
		provider:     releaseForgejo,
		releaseTag:   parseReleaseTag(tag),
		temporaryDir: t.TempDir(),
		commands:     commands,
	}
}

func nuGetFileNames(artifacts []string) []string {
	names := make([]string, 0, len(artifacts))
	for _, artifact := range artifacts {
		names = append(names, filepath.Base(artifact))
	}
	return names
}

func TestNuGetPackageReadsProjectAndPacksIt(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "App.fsproj")
	writeTestFile(t, manifest, "<Project/>")
	var evaluated []string
	var packed commandOptions
	set := nuGetTestSet(t, "app/v1.2.3-rc.1", fakePackageCommandRunner{
		requireFunc: func(string) error { return nil },
		captureFunc: func(options commandOptions) (string, error) {
			if !slices.Contains(options.env, "VersionPrefix=1.2.3") || !slices.Contains(options.env, "VersionSuffix=rc.1") {
				t.Errorf("environment = %q; want the release version", options.env)
			}
			framework := ""
			for _, arg := range options.args {
				if value, ok := strings.CutPrefix(arg, "-property:TargetFramework="); ok {
					framework = value
				}
			}
			evaluated = append(evaluated, filepath.Base(options.args[1])+":"+framework)
			switch {
			case strings.HasSuffix(options.args[1], "Lib.csproj"):
				return `{"Properties":{"PackageId":"Example.Lib","PackageVersion":"2.0.0","IsPackable":"true"},"Items":{}}`, nil
			case framework == "net10.0":
				return `{"Properties":{},"Items":{"PackageReference":[{"Identity":"Newtonsoft.Json"}],"ProjectReference":[{"FullPath":"/src/Lib/Lib.csproj"}]}}`, nil
			default:
				return `{"Properties":{"PackageId":"Example.App","PackageVersion":"1.2.3-rc.1","IsPackable":"true","TargetFrameworks":"net10.0;netstandard2.0"},"Items":{"PackageReference":[{"Identity":"Newtonsoft.Json"}],"ProjectReference":[]}}`, nil
			}
		},
		runFunc: func(options commandOptions) error {
			packed = options
			output := options.args[slices.Index(options.args, "--output")+1]
			writeTestNuGetPackage(t, filepath.Join(output, "Example.App.1.2.3-rc.1.nupkg"), "Example.App", "1.2.3-rc.1", "")
			// A referenced project that sets GeneratePackageOnBuild is packed too.
			writeTestNuGetPackage(t, filepath.Join(output, "Example.Lib.2.0.0.nupkg"), "Example.Lib", "2.0.0", "")
			return nil
		},
	})
	publication := &packagePublication{kind: packageNuGet, dir: dir, manifest: manifest}
	if err := preflightAndVerify(set, publication); err != nil {
		t.Fatal(err)
	}
	if publication.name != "Example.App" || publication.manifestName != "example.app" || publication.version != "1.2.3-rc.1" {
		t.Fatalf("publication = %s (%s) %s", publication.name, publication.manifestName, publication.version)
	}
	if want := []string{"App.fsproj:", "App.fsproj:net10.0", "App.fsproj:netstandard2.0", "Lib.csproj:"}; !slices.Equal(evaluated, want) {
		t.Fatalf("evaluated = %q; want %q", evaluated, want)
	}
	if !slices.Equal(publication.dependencies, []string{"newtonsoft.json", "example.lib"}) || !slices.Equal(publication.localDependencies, []string{"example.lib"}) {
		t.Fatalf("dependencies = %q, local = %q", publication.dependencies, publication.localDependencies)
	}
	if packed.name != "dotnet" || packed.args[0] != "pack" || !slices.Contains(packed.env, "VersionPrefix=1.2.3") {
		t.Fatalf("pack command = %q %q with %q", packed.name, packed.args, packed.env)
	}
	if got := nuGetFileNames(publication.artifacts); !slices.Equal(got, []string{"Example.App.1.2.3-rc.1.nupkg"}) {
		t.Fatalf("artifacts = %q; want only the project's package", got)
	}
}

func TestNuGetPackageRejectsUnexpectedPackedVersion(t *testing.T) {
	set := nuGetTestSet(t, "v1.2.3", fakePackageCommandRunner{
		runFunc: func(options commandOptions) error {
			output := options.args[slices.Index(options.args, "--output")+1]
			writeTestNuGetPackage(t, filepath.Join(output, "Example.9.9.9.nupkg"), "Example", "9.9.9", "")
			return nil
		},
	})
	publication := &packagePublication{kind: packageNuGet, name: "Example", version: "1.2.3", dir: t.TempDir(), manifest: "Example.csproj"}
	if err := publication.verify(set); err == nil || !strings.Contains(err.Error(), `packed with version "9.9.9"`) {
		t.Fatalf("verify() error = %v; want version mismatch", err)
	}
}

// evaluateTestProjects captures dotnet msbuild evaluations by project file name, or by
// name and variable when the evaluation sets one of them.
func evaluateTestProjects(evaluations map[string]string) fakePackageCommandRunner {
	return fakePackageCommandRunner{
		requireFunc: func(string) error { return nil },
		captureFunc: func(options commandOptions) (string, error) {
			project := filepath.Base(options.args[1])
			for _, variable := range options.env {
				if output, ok := evaluations[project+" "+variable]; ok {
					return output, nil
				}
			}
			if output, ok := evaluations[project]; ok {
				return output, nil
			}
			return "", errors.New("unexpected evaluation of " + project)
		},
	}
}

func TestPreflightNuGetPackageSelectsPackableProject(t *testing.T) {
	const (
		packable     = `{"Properties":{"PackageId":"A","PackageVersion":"1.2.3","IsPackable":"true"},"Items":{}}`
		notPackable  = `{"Properties":{"PackageId":"B","PackageVersion":"1.2.3","IsPackable":"false"},"Items":{}}`
		unrestored   = `{"Properties":{"PackageId":"A.Tests","PackageVersion":"1.2.3","IsPackable":"true"},"Items":{"PackageReference":[{"Identity":"Microsoft.NET.Test.Sdk"}]}}`
		looseVersion = `{"Properties":{"PackageId":"A","PackageVersion":"1.2","IsPackable":"true"},"Items":{}}`
	)
	for _, test := range []struct {
		name        string
		evaluations map[string]string
		want        string
		wantErr     string
		skipped     bool
	}{
		{"not packable", map[string]string{"A.csproj": notPackable}, "", "A.csproj not packable", true},
		{"without the .NET SDK", map[string]string{"A.csproj": `{"Properties":{"IsPackable":""},"Items":{}}`}, "", "A.csproj not packable", true},
		{"several not packable", map[string]string{"A.csproj": notPackable, "B.fsproj": notPackable}, "", "A.csproj, B.fsproj not packable", true},
		{"several packable", map[string]string{"A.csproj": packable, "B.fsproj": packable}, "", "found several packable projects, A.csproj, B.fsproj", false},
		{"one packable", map[string]string{"A.csproj": packable, "B.csproj": notPackable}, "A.csproj", "", false},
		{"unrestored test project", map[string]string{"A.csproj": packable, "A.Tests.csproj": unrestored, "A.Tests.csproj IsTestProject=true": notPackable}, "A.csproj", "", false},
		{"packable test project", map[string]string{"A.csproj": strings.ReplaceAll(unrestored, "A.Tests", "A"), "A.csproj IsTestProject=true": packable}, "A.csproj", "", false},
		{"loose version", map[string]string{"A.csproj": looseVersion}, "", "not a strict semantic version", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			for project := range test.evaluations {
				if !strings.Contains(project, " ") {
					writeTestFile(t, filepath.Join(dir, project), "<Project/>")
				}
			}
			publication := &packagePublication{kind: packageNuGet, dir: dir, manifest: findPackageManifest(dir, packageNuGet)}
			err := publication.preflight(nuGetTestSet(t, "v1.2.3", evaluateTestProjects(test.evaluations)))
			if test.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if publication.name != "A" || filepath.Base(publication.manifest) != test.want {
					t.Fatalf("publication = %s from %s; want A from %s", publication.name, publication.manifest, test.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) || errors.Is(err, errPackageNotPublishable) != test.skipped {
				t.Fatalf("preflight() error = %v; want %q, skipped %t", err, test.wantErr, test.skipped)
			}
		})
	}
}

func TestNuGetPackageNeedsPackagesOfReferencedProjects(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "App.csproj"), "<Project/>")
	set := nuGetTestSet(t, "v1.0.0", evaluateTestProjects(map[string]string{
		"App.csproj":  `{"Properties":{"PackageId":"App","PackageVersion":"1.0.0","IsPackable":"true"},"Items":{"ProjectReference":[{"FullPath":"/src/Lib.csproj"}]}}`,
		"Lib.csproj":  `{"Properties":{"PackageId":"Lib"},"Items":{"PackageReference":[{"Identity":"Core"}],"ProjectReference":[{"FullPath":"/src/Base.csproj"}]}}`,
		"Base.csproj": `{"Properties":{"PackageId":"Base"},"Items":{}}`,
	}))
	app := packagePublication{kind: packageNuGet, dir: dir, manifest: filepath.Join(dir, "App.csproj")}
	if err := app.preflight(set); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(app.dependencies, []string{"core", "lib", "base"}) || !slices.Equal(app.localDependencies, []string{"lib", "base"}) {
		t.Fatalf("dependencies = %q, local = %q; want only lib and base local", app.dependencies, app.localDependencies)
	}

	// Lib isn't released in this run, so only the walk through it orders App after Core.
	set.packages = []packagePublication{app}
	prepared := []preparedRelease{
		{releaseGroup: releaseGroup{tag: parseReleaseTag("app/v1.0.0")}, publications: set},
		testPreparedRelease("core/v1.0.0", packageNuGet, "core"),
	}
	var published, pending []string
	err := publishReleases(config{dryRun: true}, prepared, func(ready preparedRelease, unpublished func(packagePublication) []string) error {
		published = append(published, ready.tag.full)
		pending = append(pending, unpublished(ready.publicationList()[0])...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(published, []string{"core/v1.0.0", "app/v1.0.0"}) || !slices.Equal(pending, []string{"core"}) {
		t.Fatalf("published = %q with %q unpublished; want app after core, which it needs", published, pending)
	}
}

func TestPrebuiltNuGetPackagesAreDiscoveredOnEveryHost(t *testing.T) {
	source := t.TempDir()
	writeTestNuGetPackage(t, filepath.Join(source, "Tool.1.2.3.nupkg"), "Tool", "1.2.3", `<dependencies><dependency id="A"/><group><dependency id="B"/></group><group><dependency id="b"/></group></dependencies>`)
	writeTestNuGetPackage(t, filepath.Join(source, "Tool.win-x64.1.2.3.nupkg"), "Tool.win-x64", "1.2.3", testNuGetToolRuntime)
	writeTestNuGetPackage(t, filepath.Join(source, "Tool.linux-x64.1.2.3.nupkg"), "Tool.linux-x64", "1.2.3", testNuGetToolRuntime)
	writeTestFile(t, filepath.Join(source, "Tool.1.2.3.symbols.nupkg"), "legacy symbols")
	for _, provider := range []releaseProvider{releaseForgejo, releaseGitea, releaseGitHub} {
		t.Run(string(provider), func(t *testing.T) {
			set, err := discoverPackagesForTest(t, config{packageRegistryToken: "token", nuGetToken: "key"}, provider, source)
			if err != nil {
				t.Fatal(err)
			}
			if set == nil || len(set.packages) != 2 || set.packages[0].registry != registryHost || set.packages[1].registry != registryNuGetOrg {
				t.Fatalf("prepared packages = %#v; want the host's registry and nuget.org", set)
			}
			publication := set.packages[0]
			if publication.kind != packageNuGet || publication.name != "Tool" || publication.version != "1.2.3" {
				t.Fatalf("publication = %s %s@%s", publication.kind, publication.name, publication.version)
			}
			// The tool's own package is pushed last, so a registry that has it has the others.
			if got, want := nuGetFileNames(publication.artifacts), []string{"Tool.linux-x64.1.2.3.nupkg", "Tool.win-x64.1.2.3.nupkg", "Tool.1.2.3.nupkg"}; !slices.Equal(got, want) {
				t.Fatalf("artifacts = %q; want %q", got, want)
			}
			if !slices.Equal(publication.dependencies, []string{"a", "b"}) || publication.needsFromRegistry("a") {
				t.Fatalf("dependencies = %q; want a and b, only to order releases", publication.dependencies)
			}
			if err := set.verify(nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSelectNuGetPackagesRejectsUnrelatedPackages(t *testing.T) {
	for _, test := range []struct {
		name     string
		packages [][3]string
		want     string
	}{
		{"several packages", [][3]string{{"A", "1.2.3"}, {"B", "1.2.3"}}, "found 2 packages (A.nupkg, B.nupkg)"},
		{"runtime of another tool", [][3]string{{"A", "1.2.3"}, {"B.linux-x64", "1.2.3", testNuGetToolRuntime}}, "another .NET tool than A"},
		{"runtime with another version", [][3]string{{"A", "1.2.3"}, {"A.linux-x64", "1.2.4", testNuGetToolRuntime}}, `has version "1.2.4"`},
		{"only runtimes", [][3]string{{"A.linux-x64", "1.2.3", testNuGetToolRuntime}}, "found 0 packages"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, pkg := range test.packages {
				writeTestNuGetPackage(t, filepath.Join(dir, pkg[0]+".nupkg"), pkg[0], pkg[1], pkg[2])
			}
			if _, _, err := selectNuGetPackages(dir, ""); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("selectNuGetPackages() error = %v; want %q", err, test.want)
			}
		})
	}
}

// nuGetPush is a file pushed to a fake NuGet registry.
type nuGetPush struct {
	path, file, contents, apiKey, authorization string
}

// nuGetServer is a fake NuGet registry that serves the versions of each lowercase ID,
// and records what is pushed to it. A push of a file in failing is refused.
func nuGetServer(t *testing.T, symbols bool, versions map[string][]string, failing ...string) (*httptest.Server, *[]nuGetPush) {
	t.Helper()
	pushes := &[]nuGetPush{}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, isVersions := strings.CutPrefix(strings.TrimSuffix(r.URL.Path, "/index.json"), "/flat/")
		switch {
		case r.Method == http.MethodPut:
			if r.ContentLength <= 0 {
				t.Errorf("push to %s has no content length", r.URL.Path)
			}
			if r.Header.Get("X-NuGet-Protocol-Version") != "4.1.0" {
				t.Errorf("push to %s has no protocol version", r.URL.Path)
			}
			file, header, err := r.FormFile("package")
			if err != nil {
				t.Errorf("reading push: %v", err)
				return
			}
			contents, _ := io.ReadAll(file)
			*pushes = append(*pushes, nuGetPush{r.URL.Path, header.Filename, string(contents), r.Header.Get("X-NuGet-ApiKey"), r.Header.Get("Authorization")})
			if slices.Contains(failing, header.Filename) {
				http.Error(w, "refused key "+r.Header.Get("X-NuGet-ApiKey"), http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case isVersions && versions[id] != nil:
			_ = json.NewEncoder(w).Encode(map[string]any{"versions": versions[id]})
		case strings.HasSuffix(r.URL.Path, "/nuget/index.json") || r.URL.Path == "/v3/index.json":
			resources := []map[string]string{
				{"@id": server.URL + "/flat/", "@type": "PackageBaseAddress/3.0.0"},
				{"@id": server.URL + "/push", "@type": "PackagePublish/2.0.0"},
			}
			if symbols {
				resources = append(resources, map[string]string{"@id": server.URL + "/symbols", "@type": "SymbolPackagePublish/4.9.0"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"resources": resources})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, pushes
}

func useNuGetOrg(t *testing.T, server *httptest.Server) {
	t.Helper()
	index, token, timeout, interval := nuGetOrgIndexURL, nuGetOrgTokenURL, nuGetOrgTimeout, nuGetOrgPollInterval
	nuGetOrgIndexURL, nuGetOrgTokenURL, nuGetOrgPollInterval = server.URL+"/v3/index.json", server.URL+"/token", time.Millisecond
	t.Cleanup(func() {
		nuGetOrgIndexURL, nuGetOrgTokenURL, nuGetOrgTimeout, nuGetOrgPollInterval = index, token, timeout, interval
	})
}

func TestPublishNuGetPackagePushesPackagesAndSymbols(t *testing.T) {
	// An earlier run pushed the package of one runtime before it failed.
	server, pushes := nuGetServer(t, true, map[string][]string{"tool.linux-x64": {"1.2.3"}})
	dir := t.TempDir()
	linux, windows, main := filepath.Join(dir, "Tool.linux-x64.1.2.3.nupkg"), filepath.Join(dir, "Tool.win-x64.1.2.3.nupkg"), filepath.Join(dir, "Tool.1.2.3.nupkg")
	writeTestNuGetPackage(t, linux, "Tool.linux-x64", "1.2.3", testNuGetToolRuntime)
	writeTestNuGetPackage(t, windows, "Tool.win-x64", "1.2.3", testNuGetToolRuntime)
	writeTestFile(t, main, "package")
	writeTestFile(t, filepath.Join(dir, "Tool.1.2.3.snupkg"), "symbols")
	set := nuGetTestSet(t, "v1.2.3", nil)
	set.cfg.packageRegistryURL = server.URL
	set.cfg.packageRegistryUsername = "user"
	publication := &packagePublication{kind: packageNuGet, name: "Tool", version: "1.2.3", artifacts: []string{linux, windows, main}}
	if err := publication.publish(set); err != nil {
		t.Fatal(err)
	}
	auth := basicAuth("user", "secret")
	if len(*pushes) != 3 || (*pushes)[0].file != "Tool.win-x64.1.2.3.nupkg" {
		t.Fatalf("pushes = %#v; want the missing runtime first", *pushes)
	}
	if want := []nuGetPush{{"/push", "Tool.1.2.3.nupkg", "package", "secret", auth}, {"/symbols", "Tool.1.2.3.snupkg", "symbols", "secret", auth}}; !slices.Equal((*pushes)[1:], want) {
		t.Fatalf("pushes = %#v; want %#v", (*pushes)[1:], want)
	}
	if !publication.indexingDeadline.IsZero() {
		t.Fatal("a package on the git host waits to be indexed")
	}
}

func TestPublishNuGetPackageSkipsSymbolsThatRegistryDoesNotAccept(t *testing.T) {
	server, pushes := nuGetServer(t, false, nil)
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "A.1.2.3.nupkg"), "package")
	writeTestFile(t, filepath.Join(dir, "A.1.2.3.snupkg"), "symbols")
	set := nuGetTestSet(t, "v1.2.3", nil)
	set.cfg.packageRegistryURL = server.URL
	publication := &packagePublication{kind: packageNuGet, name: "A", version: "1.2.3", artifacts: []string{filepath.Join(dir, "A.1.2.3.nupkg")}}
	if err := publication.publish(set); err != nil {
		t.Fatal(err)
	}
	if len(*pushes) != 1 || (*pushes)[0].path != "/push" {
		t.Fatalf("pushes = %#v; want only the package", *pushes)
	}
}

func TestPublishNuGetPackageReportsRefusedPushes(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "A.1.2.3.nupkg"), "package")
	writeTestFile(t, filepath.Join(dir, "A.1.2.3.snupkg"), "symbols")
	publication := &packagePublication{kind: packageNuGet, registry: registryNuGetOrg, name: "A", version: "1.2.3", artifacts: []string{filepath.Join(dir, "A.1.2.3.nupkg")}}
	set := func() *packagePublicationSet {
		return &packagePublicationSet{cfg: config{nuGetToken: "org-key"}, provider: releaseForgejo}
	}

	server, _ := nuGetServer(t, true, nil, "A.1.2.3.nupkg")
	useNuGetOrg(t, server)
	if err := publication.publish(set()); err == nil || !strings.Contains(err.Error(), "refused key [REDACTED]") {
		t.Fatalf("publish() error = %v; want a refused push without the key", err)
	}

	output := captureHumanOutput(t)
	server, pushes := nuGetServer(t, true, nil, "A.1.2.3.snupkg")
	useNuGetOrg(t, server)
	if err := publication.publish(set()); err != nil {
		t.Fatalf("a refused symbol package failed publication: %v", err)
	}
	if !strings.Contains(output.String(), "its symbol package is not") || strings.Contains(output.String(), "org-key") {
		t.Fatalf("output = %q; want a warning without the key", output.String())
	}
	if len(*pushes) != 2 || (*pushes)[0].apiKey != "org-key" || (*pushes)[0].authorization != "" {
		t.Fatalf("pushes = %#v; want only the nuget.org key", *pushes)
	}
}

func TestNuGetOrgTrustedPublishingExchangesIDToken(t *testing.T) {
	registry, pushes := nuGetServer(t, true, nil)
	useNuGetOrg(t, registry)
	exchange := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/id" && r.URL.Query().Get("api-version") == "2" && r.URL.Query().Get("audience") == nuGetTokenAudience && r.Header.Get("Authorization") == "Bearer request-token":
			_, _ = w.Write([]byte(`{"value":"id-token"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/token" && r.Header.Get("Authorization") == "Bearer id-token":
			var request map[string]string
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["username"] != "publisher" || request["tokenType"] != "ApiKey" {
				t.Errorf("token request = %v, %v", request, err)
			}
			_, _ = w.Write([]byte(`{"apiKey":"short-lived"}`))
		default:
			http.Error(w, "unexpected request", http.StatusUnauthorized)
		}
	}))
	defer exchange.Close()
	nuGetOrgTokenURL = exchange.URL + "/token"
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", exchange.URL+"/id?api-version=2")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "request-token")

	artifact := filepath.Join(t.TempDir(), "A.1.2.3.nupkg")
	writeTestFile(t, artifact, "package")
	set := &packagePublicationSet{cfg: config{nuGetTrustedPublishing: true, nuGetUsername: "publisher"}}
	publication := &packagePublication{kind: packageNuGet, registry: registryNuGetOrg, name: "A", version: "1.2.3", artifacts: []string{artifact}}
	if err := publication.publish(set); err != nil {
		t.Fatal(err)
	}
	if len(*pushes) != 1 || (*pushes)[0].apiKey != "short-lived" {
		t.Fatalf("pushes = %#v; want the exchanged key", *pushes)
	}
}

func TestValidateNuGetTrustedPublishingRequiresUsername(t *testing.T) {
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://token.example")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "request-token")
	cfg := config{nuGetTrustedPublishing: true}
	if err := validatePublicRegistryConfig(cfg, registryNuGetOrg); err == nil || !strings.Contains(err.Error(), "NUGET_USERNAME") {
		t.Fatalf("error = %v; want missing username", err)
	}
	if missing := missingRegistryVariables(cfg, registryNuGetOrg); !slices.Equal(missing, []string{"NUGET_USERNAME"}) {
		t.Fatalf("missing variables = %q; want NUGET_USERNAME", missing)
	}
	cfg.nuGetUsername = "publisher"
	if err := validatePublicRegistryConfig(cfg, registryNuGetOrg); err != nil {
		t.Fatal(err)
	}
	cfg.nuGetToken = "key"
	if err := validatePublicRegistryConfig(cfg, registryNuGetOrg); err == nil || !strings.Contains(err.Error(), "cannot both be set") {
		t.Fatalf("error = %v; want token and trusted publishing rejected", err)
	}
}

func TestLookupNuGetMatchesNormalizedVersions(t *testing.T) {
	server, _ := nuGetServer(t, true, map[string][]string{"example.app": {"1.2.2", "1.2.3-rc.1"}})
	useNuGetOrg(t, server)
	host := nuGetTestSet(t, "v1.2.3", nil)
	host.cfg.packageRegistryURL = server.URL
	for _, set := range []*packagePublicationSet{host, {}} {
		registry := registryHost
		if set != host {
			registry = registryNuGetOrg
		}
		for version, want := range map[string]bool{"1.2.3-RC.1+build.5": true, "1.2.3": false} {
			publication := packagePublication{kind: packageNuGet, registry: registry, name: "Example.App", version: version}
			if existing, err := publication.lookup(set); err != nil || existing.served != want {
				t.Fatalf("%q lookup of %s = %#v, %v; want served %t", registry, version, existing, err, want)
			}
		}
		missing := packagePublication{kind: packageNuGet, registry: registry, name: "Missing", version: "1.2.3"}
		if existing, err := missing.lookup(set); err != nil || existing.served {
			t.Fatalf("lookup of a missing package = %#v, %v", existing, err)
		}
	}
}

func TestPublishReleasesWaitsForNuGetOrgToServeDependencies(t *testing.T) {
	release := func(tag string, name string, dependencies []string, local []string) preparedRelease {
		ready := testPreparedRelease(tag, packageNuGet, name, dependencies...)
		ready.publications.packages[0].registry = registryNuGetOrg
		ready.publications.packages[0].version = "1.0.0"
		ready.publications.packages[0].localDependencies = local
		return ready
	}
	for _, test := range []struct {
		name   string
		served bool
		want   string
	}{
		{"served", true, "a/v1.0.0,b/v1.0.0,c/v1.0.0"},
		// c only references a's project, so it doesn't need nuget.org to serve it.
		{"not served in time", false, "a/v1.0.0,c/v1.0.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			versions := map[string][]string{}
			if test.served {
				versions["a"] = []string{"1.0.0"}
			}
			server, _ := nuGetServer(t, true, versions)
			useNuGetOrg(t, server)
			prepared := []preparedRelease{
				release("b/v1.0.0", "b", []string{"a"}, nil),
				release("c/v1.0.0", "c", []string{"a"}, []string{"a"}),
				release("a/v1.0.0", "a", nil, nil),
			}
			var published []string
			err := publishReleases(config{}, prepared, func(ready preparedRelease, _ func(packagePublication) []string) error {
				published = append(published, ready.tag.full)
				if ready.tag.full == "a/v1.0.0" {
					ready.publications.packages[0].indexingDeadline = time.Now().Add(20 * time.Millisecond)
				}
				return nil
			})
			if got := strings.Join(published, ","); got != test.want {
				t.Fatalf("published = %s; want %s", got, test.want)
			}
			if test.served != (err == nil) || (err != nil && !strings.Contains(err.Error(), "b/v1.0.0: skipped because nuget.org does not serve a@1.0.0 yet")) {
				t.Fatalf("publishReleases() error = %v", err)
			}
		})
	}
}

func TestPublishReleasesVerifiesProjectReferencesInDryRun(t *testing.T) {
	prepared := []preparedRelease{
		testPreparedRelease("a/v1.0.0", packageNuGet, "a"),
		testPreparedRelease("b/v1.0.0", packageNuGet, "b", "a"),
	}
	prepared[1].publications.packages[0].localDependencies = []string{"a"}
	err := publishReleases(config{dryRun: true}, prepared, func(ready preparedRelease, unpublished func(packagePublication) []string) error {
		if pending := unpublished(ready.publicationList()[0]); len(pending) != 0 {
			t.Errorf("%s needs %q; want project references built from source", ready.tag.full, pending)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGitHubNuGetRegistryURL(t *testing.T) {
	for override, want := range map[string]string{
		"":                                     "https://nuget.pkg.github.com/owner/",
		"https://maven.pkg.github.com/owner/r": "https://nuget.pkg.github.com/owner/",
		"https://nuget.github.example/owner":   "https://nuget.github.example/owner/",
	} {
		cfg := config{packageRegistryOwner: "owner", packageRegistryURL: override}
		applyPackageRegistryDefaults(&cfg, releaseGitHub)
		set := &packagePublicationSet{cfg: cfg, provider: releaseGitHub}
		if got := set.registryURL(packageNuGet); got != want {
			t.Errorf("registry URL with override %q = %q; want %q", override, got, want)
		}
	}
}
