package flakerelease

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDeclaredPackageNames(t *testing.T) {
	for _, test := range []struct {
		name  string
		kind  packageKind
		files map[string]string
		want  []string
	}{
		{"cargo", packageCargo, map[string]string{"Cargo.toml": "[package]\nname = \"app\"\nversion.workspace = true\n"}, []string{"app"}},
		{"go", packageGo, map[string]string{"go.mod": "module example.com/app\n"}, []string{"example.com/app"}},
		{"npm without version", packageNPM, map[string]string{"package.json": `{"name":"@owner/app"}`}, []string{"@owner/app"}},
		{"invalid npm", packageNPM, map[string]string{"package.json": `{"name":`}, nil},
		{"gleam", packageGleam, map[string]string{"gleam.toml": `name = "app"`}, []string{"app"}},
		{"rebar3", packageRebar3, map[string]string{"rebar.config": "", "src/app.app.src": `{application, app, []}.`}, []string{"app"}},
		{"swift", packageSwift, map[string]string{"Package.swift": `let package = Package(name: "App")`}, []string{"owner.app"}},
		{"nuget ID", packageNuGet, map[string]string{"App.csproj": `<Project><PropertyGroup><PackageId>Owner.App</PackageId></PropertyGroup></Project>`}, []string{"owner.app"}},
		{"nuget assembly", packageNuGet, map[string]string{"App.csproj": `<Project><PropertyGroup><PackageId>$(Prefix).App</PackageId><AssemblyName>Assembly</AssemblyName></PropertyGroup></Project>`}, []string{"assembly"}},
		{"nuget projects", packageNuGet, map[string]string{
			"App.csproj":   `<Project>`,
			"Tests.csproj": `<Project><PropertyGroup><IsPackable>false</IsPackable></PropertyGroup></Project>`,
		}, []string{"app"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, contents := range test.files {
				writeTestFile(t, filepath.Join(dir, filepath.FromSlash(name)), contents)
			}
			if got := declaredPackageNames(config{packageRegistryOwner: "Owner"}, findPackageManifest(dir, test.kind), test.kind); !slices.Equal(got, test.want) {
				t.Fatalf("declaredPackageNames() = %q; want %q", got, test.want)
			}
		})
	}
}

func TestDeclaredPublications(t *testing.T) {
	output := captureHumanOutput(t)
	sources := map[string]string{}
	for name, manifest := range map[string]string{
		"app":     `{"name":"app","version":"not a version"}`,
		"private": `{"name":"private","private":true}`,
		"invalid": `{"name":`,
	} {
		sources[name] = t.TempDir()
		writeTestFile(t, filepath.Join(sources[name], "package.json"), manifest)
	}
	source := func(pkg string) (nixSource, error) { return nixSource{root: sources[pkg]}, nil }
	group := releaseGroup{packages: []releasePackagePlan{{pkg: "app", version: "1.2.3"}, {pkg: "private"}, {pkg: "invalid"}, {pkg: "sourceless"}}}

	set := declaredPublications(config{npmjsToken: "token"}, releaseForgejo, group, source)
	if set == nil || len(set.packages) != 1 {
		t.Fatalf("declaredPublications() = %#v; want only app", set)
	}
	if got := set.packages[0]; got.manifestName != "app" || got.version != "1.2.3" || got.registry != registryNPMJS || got.kind != packageNPM {
		t.Fatalf("declared publication = %#v; want app@1.2.3 on npmjs.com", got)
	}
	if got := output.String(); strings.Count(got, "warning:") != 1 || !strings.Contains(got, sources["invalid"]) {
		t.Fatalf("output = %q; want a warning about the invalid manifest", got)
	}

	// Unlike a package without a source, one that can't be evaluated may have one.
	output.Reset()
	group.packages = []releasePackagePlan{{pkg: "sourceless"}, {pkg: "unevaluable", err: errors.New("failed")}}
	if set := declaredPublications(config{npmjsToken: "token"}, releaseForgejo, group, source); set != nil {
		t.Fatalf("declaredPublications() = %#v; want nil without a source", set)
	}
	if got := output.String(); strings.Count(got, "warning:") != 1 || !strings.Contains(got, "source of unevaluable") {
		t.Fatalf("output = %q; want a warning about unevaluable", got)
	}
	if set := declaredPublications(config{}, releaseForgejo, group, source); set != nil {
		t.Fatalf("declaredPublications() = %#v; want nil without a registry", set)
	}
}
