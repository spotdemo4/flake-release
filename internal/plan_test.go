package flakerelease

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/fatih/color"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

func planTestConfig() config {
	return config{
		gitRepository:             "owner/app",
		gitServerURL:              "https://git.example",
		gitToken:                  "token",
		containerRegistry:         "git.example",
		containerRegistryUsername: "user",
		containerRegistryPassword: "password",
		packageRegistryOwner:      "owner",
		packageRegistryURL:        "https://git.example",
	}
}

// planTestRelease returns a release of a Cargo package published to crates.io, whose
// source also has an npm package, and of a container image.
func planTestRelease(t *testing.T, cfg config) (preparedRelease, func(string) (nixSource, error)) {
	t.Helper()
	source := t.TempDir()
	writeTestFile(t, filepath.Join(source, "Cargo.toml"), "[package]\nname = \"app\"\n")
	writeTestFile(t, filepath.Join(source, "package.json"), `{"name":"app","version":"1.2.3"}`)
	linux := platform{OS: "linux", Arch: "amd64"}
	ready := preparedRelease{
		releaseGroup: releaseGroup{
			tag: parseReleaseTag("v1.2.3"),
			packages: []releasePackagePlan{
				{pkg: "app", pname: "app", version: "1.2.3", platform: linux},
				// shares app's source, so its packages are only listed once
				{pkg: "app-arm", pname: "app", version: "1.2.3", platform: platform{OS: "linux", Arch: "arm64"}},
				{pkg: "image", imageName: "app", imageTag: "1.2.3", platform: linux},
			},
		},
		imageRepository: "owner/app",
		publications: &packagePublicationSet{cfg: cfg, provider: releaseForgejo, packages: []packagePublication{{
			kind:        packageCargo,
			registry:    registryCratesIO,
			name:        "app",
			version:     "1.2.3",
			nixPackages: []nixPackageVersion{{pkg: "app"}, {pkg: "app-arm"}},
		}}},
	}
	return ready, func(pkg string) (nixSource, error) {
		if pkg == "image" {
			return nixSource{}, nil
		}
		return nixSource{root: source}, nil
	}
}

func TestConfirmReleasesPrintsPlan(t *testing.T) {
	server := useRegistryServer(t, nil)
	previous := cratesIOIndexURL
	cratesIOIndexURL = server.URL
	t.Cleanup(func() { cratesIOIndexURL = previous })
	images := testImageRegistry(t)
	output := captureHumanOutput(t)
	cfg := planTestConfig()
	cfg.cratesIOToken = "token"
	cfg.containerRegistry = images.containerRegistry
	pushTestImage(t, cfg, "owner/app", "1.2.3-amd64", v1.Platform{OS: "linux", Architecture: "amd64"}, nil)
	ready, source := planTestRelease(t, cfg)

	proceed, err := confirmReleases(cfg, releaseForgejo, 2, []preparedRelease{ready}, source, true, strings.NewReader("y\n"))
	if err != nil || !proceed {
		t.Fatalf("confirmReleases() = %t, %v; want true", proceed, err)
	}
	_, got, _ := strings.Cut(output.String(), "\nRelease plan\n")
	want := `v1.2.3 to https://git.example/owner/app
|-- app (linux/amd64)
|   |-- release artifact
|   |-- cargo package app@1.2.3 to crates.io
|   |-- cargo package to Forgejo at https://git.example/api/packages/owner/cargo/ (missing PACKAGE_REGISTRY_TOKEN)
|   |-- npm package to Forgejo at https://git.example/api/packages/owner/npm/ (missing PACKAGE_REGISTRY_TOKEN)
|   ` + "`" + `-- npm package to npmjs.com (missing NPMJS_TOKEN or NPMJS_TRUSTED_PUBLISHING)
|-- app-arm (linux/arm64)
|   ` + "`" + `-- release artifact
|-- image (linux/amd64)
|   ` + "`" + `-- container image to ` + images.containerRegistry + `/owner/app:1.2.3 (already published)
` + "`" + `-- delete artifacts of older releases, keeping 2 releases including this one

Would you like to proceed? [y/N] `
	if got != want {
		t.Fatalf("output:\n%s\nwant:\n%s", got, want)
	}
}

func TestConfirmReleasesPrintsPlanWithoutAsking(t *testing.T) {
	output := captureHumanOutput(t)
	cfg := planTestConfig()
	ready := preparedRelease{releaseGroup: releaseGroup{tag: parseReleaseTag("v1.2.3")}, changelogOnly: true}

	proceed, err := confirmReleases(cfg, releaseForgejo, 0, []preparedRelease{ready}, nil, false, iotest.ErrReader(errors.New("read")))
	if err != nil || !proceed {
		t.Fatalf("confirmReleases() = %t, %v; want true", proceed, err)
	}
	if got, want := output.String(), "\nRelease plan\nv1.2.3 to https://git.example/owner/app\n`-- changelog only\n"; !strings.HasSuffix(got, want) {
		t.Fatalf("output = %q; want it to end with %q", got, want)
	}
}

func TestPlanPublicationShowsWhatTheRegistryHas(t *testing.T) {
	captureHumanOutput(t)
	pypi := packagePublication{kind: packagePyPI, name: "app", version: "1.2.3", artifacts: []string{"/dist/app-1.2.3.tar.gz", "/dist/app-1.2.3-py3-none-any.whl"}}
	cargo := packagePublication{kind: packageCargo, name: "app", version: "1.2.3"}
	for _, test := range []struct {
		name        string
		publication packagePublication
		path        string
		body        string
		want        string
	}{
		{"absent", cargo, "", "", ""},
		{"served", cargo, "/api/packages/owner/cargo/3/a/app", `{"name":"app","vers":"1.2.3"}`, "already published"},
		{"other version", cargo, "/api/packages/owner/cargo/3/a/app", `{"name":"app","vers":"1.2.2"}`, ""},
		{"partly served", pypi, "/api/packages/owner/pypi/simple/app", `<a href="x">app-1.2.3.tar.gz</a>`, "partly published"},
		{"failed", cargo, "/api/packages/owner/cargo/3/a/app", "status:500", "can't check whether it is already published"},
	} {
		t.Run(test.name, func(t *testing.T) {
			set := hostLookupSet(useRegistryServer(t, map[string]string{test.path: test.body}), test.publication)
			ready := preparedRelease{releaseGroup: releaseGroup{tag: parseReleaseTag("v1.2.3")}, publications: set}
			if node := planPublication(set.cfg, set.provider, ready, set.packages[0]); node.note != test.want || node.blocked != "" {
				t.Fatalf("planPublication() = %#v; want note %q", node, test.want)
			}
			// The release looks the version up again before it publishes.
			if got := set.packages[0]; got.checked || got.served || len(got.artifacts) != len(test.publication.artifacts) {
				t.Fatalf("planning changed the publication: %#v", got)
			}
		})
	}
}

func TestPlanPublicationShowsStagedReleases(t *testing.T) {
	captureHumanOutput(t)
	for status, want := range map[string]planNode{
		"staged":   {note: "already published, waiting for approval at https://hex.example/approve"},
		"approved": {note: "already published"},
		"rejected": {blocked: "staged release rejected"},
	} {
		t.Run(status, func(t *testing.T) {
			server := useRegistryServer(t, map[string]string{
				"/packages/app/releases/1.2.3/staged": `{"status":"` + status + `","html_url":"https://hex.example/approve"}`,
			})
			previous := hexPMAPIURL
			hexPMAPIURL = server.URL
			t.Cleanup(func() { hexPMAPIURL = previous })
			// a rebar3 package has only its manifest name until it is built
			set := &packagePublicationSet{cfg: config{hexPMToken: "token"}, packages: []packagePublication{{kind: packageRebar3, registry: registryHexPM, manifestName: "app"}}}
			ready := preparedRelease{releaseGroup: releaseGroup{tag: parseReleaseTag("v1.2.3")}, publications: set}
			node := planPublication(set.cfg, releaseForgejo, ready, set.packages[0])
			if node.note != want.note || node.blocked != want.blocked || node.label != "rebar3 package app@1.2.3 to hex.pm" {
				t.Fatalf("planPublication() = %#v; want %#v", node, want)
			}
		})
	}
}

func TestPrintPlanNodeColorsMissingVariablesRed(t *testing.T) {
	output := captureHumanOutput(t)
	errorColor.EnableColor()
	t.Cleanup(errorColor.DisableColor)

	printPlanNode(planNode{label: "release", children: []planNode{{label: "a"}, {label: "b", blocked: missingVariables([]string{"B_USER", "B_TOKEN"})}}}, "", "")

	want := "release\n|-- a\n`-- \x1b[31mb (missing B_USER, B_TOKEN)\x1b[0m\n"
	if got := output.String(); got != want {
		t.Fatalf("output = %q; want %q", got, want)
	}
}

func TestConfirmReleasesShowsFailedReleases(t *testing.T) {
	output := captureHumanOutput(t)
	cfg := planTestConfig()
	ready := preparedRelease{releaseGroup: releaseGroup{tag: parseReleaseTag("v1.2.3")}, changelogOnly: true}
	failed := testPreparedRelease("a/v1.0.0", packageCargo, "a")
	failed.err = errors.New("invalid manifest")
	prepared := []preparedRelease{failed, testPreparedRelease("b/v1.0.0", packageCargo, "b", "a"), ready}

	proceed, err := confirmReleases(cfg, releaseForgejo, 0, prepared, nil, true, strings.NewReader("y\n"))
	if err != nil || !proceed {
		t.Fatalf("confirmReleases() = %t, %v; want true", proceed, err)
	}
	want := "\nRelease plan\na/v1.0.0 (failed)\nb/v1.0.0 (skipped because a/v1.0.0 failed)\nv1.2.3 to https://git.example/owner/app\n`-- changelog only\n\nWould you like to proceed? [y/N] "
	if got := output.String(); !strings.HasSuffix(got, want) {
		t.Fatalf("output = %q; want it to end with %q", got, want)
	}

	// Nothing is left to ask about, nor to need a token for.
	output.Reset()
	cfg.gitToken = ""
	proceed, err = confirmReleases(cfg, releaseForgejo, 0, prepared[:2], nil, true, iotest.ErrReader(errors.New("read")))
	if err != nil || !proceed {
		t.Fatalf("confirmReleases() = %t, %v; want true", proceed, err)
	}
	if strings.Contains(output.String(), "[y/N]") {
		t.Fatalf("asked for confirmation with nothing to release:\n%s", output)
	}
}

func TestConfirmReleasesRequiresReleaseVariables(t *testing.T) {
	output := captureHumanOutput(t)
	cfg := planTestConfig()
	cfg.gitToken = ""
	cfg.containerRegistryPassword = ""
	ready, source := planTestRelease(t, cfg)

	proceed, err := confirmReleases(cfg, releaseForgejo, 0, []preparedRelease{ready}, source, true, strings.NewReader("y\n"))
	if proceed || err == nil || !strings.Contains(err.Error(), "GIT_TOKEN") {
		t.Fatalf("confirmReleases() = %t, %v; want a GIT_TOKEN error", proceed, err)
	}
	if got := output.String(); !strings.Contains(got, "v1.2.3 to https://git.example/owner/app (missing GIT_TOKEN)\n") || strings.Contains(got, "[y/N]") {
		t.Fatalf("output = %s; want the plan without a prompt", got)
	}
}

func TestConfirmReleasesDryRunDoesNotAsk(t *testing.T) {
	output := captureHumanOutput(t)
	cfg := planTestConfig()
	cfg.dryRun = true
	cfg.gitToken = ""
	cfg.containerRegistryPassword = ""
	ready, source := planTestRelease(t, cfg)

	proceed, err := confirmReleases(cfg, releaseForgejo, 0, []preparedRelease{ready}, source, true, iotest.ErrReader(errors.New("read")))
	if err != nil || !proceed {
		t.Fatalf("confirmReleases() = %t, %v; want true", proceed, err)
	}
	if strings.Contains(output.String(), "[y/N]") {
		t.Fatalf("dry run asked for confirmation:\n%s", output)
	}
}

func TestConfirm(t *testing.T) {
	for _, test := range []struct {
		input   string
		want    bool
		prompts int
	}{
		{"y\n", true, 1},
		{"YES\r\n", true, 1},
		{"n\n", false, 1},
		{"\n", false, 1},
		{"", false, 1},
		{"maybe\ny\n", true, 2},
	} {
		output := captureHumanOutput(t)
		got, err := confirm("Proceed?", strings.NewReader(test.input))
		if err != nil || got != test.want {
			t.Errorf("confirm(%q) = %t, %v; want %t", test.input, got, err, test.want)
		}
		if prompts := strings.Count(output.String(), "Proceed? [y/N] "); prompts != test.prompts {
			t.Errorf("confirm(%q) asked %d times; want %d", test.input, prompts, test.prompts)
		}
	}

	if _, err := confirm("Proceed?", iotest.ErrReader(errors.New("broken"))); err == nil {
		t.Error("confirm() ignored a read error")
	}
}

func TestMissingRegistryVariables(t *testing.T) {
	for _, target := range append([]packageTarget{{registry: registryHost}}, publicRegistries...) {
		if missing := missingRegistryVariables(config{}, target.registry); len(missing) == 0 || slices.Contains(missing, "") {
			t.Errorf("missing variables for %q = %q", target.registry, missing)
		}
	}
	got := missingRegistryVariables(config{mavenCentralToken: "token"}, registryMavenCentral)
	if want := []string{"MAVEN_CENTRAL_USERNAME", "MAVEN_CENTRAL_SIGNING_KEY"}; !slices.Equal(got, want) {
		t.Errorf("missing Maven Central variables = %q; want %q", got, want)
	}
	if got := missingRegistryVariables(config{npmjsTrustedPublishing: true}, registryNPMJS); len(got) != 0 {
		t.Errorf("missing variables with trusted publishing = %q; want none", got)
	}
}

func TestManifestOptsOut(t *testing.T) {
	for _, test := range []struct {
		name     string
		kind     packageKind
		registry packageRegistry
		manifest string
		contents string
		want     bool
	}{
		{"private npm", packageNPM, registryNPMJS, "package.json", `{"private":true}`, true},
		{"public npm", packageNPM, registryNPMJS, "package.json", `{"name":"a"}`, false},
		{"cargo", packageCargo, registryCratesIO, "Cargo.toml", "[package]\nname = \"a\"\n", false},
		{"cargo publish false", packageCargo, registryCratesIO, "Cargo.toml", "[package]\npublish = false\n", true},
		{"cargo publish list", packageCargo, registryCratesIO, "Cargo.toml", "[package]\npublish = [\"crates-io\"]\n", false},
		{"cargo publish list without registry", packageCargo, registryHost, "Cargo.toml", "[package]\npublish = [\"crates-io\"]\n", true},
		{"cargo workspace", packageCargo, registryCratesIO, "Cargo.toml", "[workspace]\nmembers = []\n", true},
		{"cargo inherited publish", packageCargo, registryCratesIO, "member/Cargo.toml", "[package]\npublish.workspace = true\n", true},
		{"private pypi", packagePyPI, registryPyPI, "pyproject.toml", "[project]\nclassifiers = [\"Private :: Do Not Upload\"]\n", true},
		{"private pypi on host", packagePyPI, registryHost, "pyproject.toml", "[project]\nclassifiers = [\"Private :: Do Not Upload\"]\n", false},
		{"go", packageGo, registryPkgGoDev, "go.mod", "module a\n", false},
		{"nuget", packageNuGet, registryNuGetOrg, "A.csproj", `<Project Sdk="Microsoft.NET.Sdk"/>`, false},
		{"nuget not packable", packageNuGet, registryNuGetOrg, "A.csproj", `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup/><PropertyGroup><IsPackable>False</IsPackable></PropertyGroup></Project>`, true},
		{"nuget test project", packageNuGet, registryNuGetOrg, "A.csproj", `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><IsTestProject>true</IsTestProject></PropertyGroup></Project>`, true},
		{"nuget test package", packageNuGet, registryNuGetOrg, "A.csproj", `<Project Sdk="Microsoft.NET.Sdk"><ItemGroup><PackageReference Include="Microsoft.NET.Test.Sdk"/></ItemGroup></Project>`, true},
		{"nuget web project", packageNuGet, registryNuGetOrg, "A.csproj", `<Project Sdk="Microsoft.NET.Sdk.Web"/>`, true},
		{"nuget packable web project", packageNuGet, registryNuGetOrg, "A.csproj", `<Project Sdk="Microsoft.NET.Sdk.Web"><PropertyGroup><IsPackable>true</IsPackable><IsTestProject>true</IsTestProject></PropertyGroup></Project>`, false},
		{"prebuilt nuget", packageNuGet, registryNuGetOrg, "A.nupkg", "zip", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			manifest := filepath.Join(root, filepath.FromSlash(test.manifest))
			if filepath.Dir(manifest) != root {
				writeTestFile(t, filepath.Join(root, "Cargo.toml"), "[workspace.package]\npublish = false\n")
			}
			writeTestFile(t, manifest, test.contents)
			if got := manifestOptsOut(root, manifest, test.kind, test.registry); got != test.want {
				t.Fatalf("manifestOptsOut() = %t; want %t", got, test.want)
			}
		})
	}
}

func TestManifestOptsOutConsidersEveryNuGetProject(t *testing.T) {
	root := t.TempDir()
	manifest := filepath.Join(root, "A.Tests.csproj")
	writeTestFile(t, manifest, `<Project><PropertyGroup><IsPackable>false</IsPackable></PropertyGroup></Project>`)
	if !manifestOptsOut(root, manifest, packageNuGet, registryNuGetOrg) {
		t.Fatal("a source with only a test project doesn't opt out")
	}
	writeTestFile(t, filepath.Join(root, "A.csproj"), `<Project Sdk="Microsoft.NET.Sdk"/>`)
	if manifestOptsOut(root, manifest, packageNuGet, registryNuGetOrg) {
		t.Fatal("a packable project next to a test project opts out")
	}
}

func TestAsksForConfirmation(t *testing.T) {
	ciVariables := []string{"CI", "GITHUB_ACTIONS", "GITEA_ACTIONS", "FORGEJO_ACTIONS"}
	for _, name := range ciVariables {
		t.Setenv(name, "")
	}
	for _, test := range []struct {
		name    string
		dryRun  bool
		stdin   bool
		stderr  bool
		want    bool
		wantErr bool
	}{
		{name: "terminal", stdin: true, stderr: true, want: true},
		{name: "redirected stderr", stdin: true, wantErr: true},
		{name: "redirected stdin", stderr: true},
		{name: "both redirected"},
		{name: "dry run", dryRun: true, stdin: true, stderr: true},
		{name: "dry run with redirected stderr", dryRun: true, stdin: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := asksForConfirmation(config{dryRun: test.dryRun}, test.stdin, test.stderr)
			if got != test.want || (err != nil) != test.wantErr {
				t.Fatalf("asksForConfirmation() = %t, %v; want %t, error %t", got, err, test.want, test.wantErr)
			}
		})
	}
	for _, name := range ciVariables {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "true")
			for _, stderr := range []bool{true, false} {
				if got, err := asksForConfirmation(config{}, true, stderr); got || err != nil {
					t.Fatalf("asksForConfirmation() = %t, %v with %s set; want false", got, err, name)
				}
			}
		})
	}
}

// interruptingReader interrupts the process when it is read, then never answers.
type interruptingReader struct {
	t       *testing.T
	reading chan struct{}
}

func (reader interruptingReader) Read([]byte) (int, error) {
	close(reader.reading)
	process, err := os.FindProcess(os.Getpid())
	if err == nil {
		err = process.Signal(os.Interrupt)
	}
	if err != nil {
		reader.t.Errorf("interrupting: %v", err)
		return 0, err
	}
	select {}
}

func TestConfirmOrInterruptTreatsInterruptAsNo(t *testing.T) {
	captureHumanOutput(t)
	// A signal doesn't order the writes before and after it, so they can't share a buffer.
	color.Error = io.Discard
	reader := interruptingReader{t: t, reading: make(chan struct{})}
	proceed, err := confirmOrInterrupt("Proceed?", reader)
	<-reader.reading
	if err != nil || proceed {
		t.Fatalf("confirmOrInterrupt() = %t, %v; want false", proceed, err)
	}
}

func TestPlanArtifactOmitsImageWithMismatchedTag(t *testing.T) {
	ready := preparedRelease{releaseGroup: releaseGroup{tag: parseReleaseTag("v1.2.3")}, imageRepository: "owner/app"}
	plan := releasePackagePlan{pkg: "image", pname: "app", version: "1.2.3", imageName: "app", imageTag: "latest", platform: platform{OS: "linux", Arch: "amd64"}}
	if node := planArtifact(planTestConfig(), ready, plan); node.label != "no release artifact" || node.note != "" {
		t.Fatalf("planArtifact() = %#v; want no release artifact", node)
	}
}
