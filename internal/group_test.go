package flakerelease

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// evalPackageGroup lists the packages in a Nix expression, without a flake or a store.
func evalPackageGroup(t *testing.T, value string, sources bool) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("nix-instantiate"); err != nil {
		t.Skip("nix-instantiate is not on PATH")
	}
	t.Setenv("NIX_STATE_DIR", t.TempDir())
	expression := fmt.Sprintf("(%s) %t (%s)", packageGroupFunction, sources, value)
	out, err := exec.CommandContext(t.Context(), "nix-instantiate", "--store", "dummy://", "--eval", "--strict", "--json", "--expr", expression).CombinedOutput()
	return string(out), err
}

func TestPackageGroupFunction(t *testing.T) {
	const drv = `{ type = "derivation"; }`
	const built = `{ type = "derivation"; src = { type = "derivation"; }; }`
	// lib.fileset.toSource and paths need no build.
	const copied = `{ type = "derivation"; src = { outPath = "/nix/store/source"; }; }`
	tests := []struct {
		name    string
		value   string
		sources bool
		want    []flakePackage
	}{
		{name: "package", value: drv, want: []flakePackage{{path: "group"}}},
		{name: "set", value: `{ b = ` + drv + `; a = ` + drv + `; }`, want: []flakePackage{{path: "group.a"}, {path: "group.b"}}},
		{name: "nested sets", value: `{ js = { client = ` + drv + `; }; go = ` + drv + `; }`, want: []flakePackage{{path: "group.go"}, {path: "group.js.client"}}},
		{name: "quoted name", value: `{ "v1.2" = ` + drv + `; }`, want: []flakePackage{{path: `group."v1.2"`}}},
		{
			name:    "sources",
			value:   `{ a = ` + drv + `; b = ` + built + `; c = ` + copied + `; d = { type = "derivation"; src = null; }; }`,
			sources: true,
			want:    []flakePackage{{path: "group.a"}, {path: "group.b", source: true}, {path: "group.c"}, {path: "group.d"}},
		},
		{name: "sources are only looked up for a build", value: `{ type = "derivation"; src = throw "read"; }`, want: []flakePackage{{path: "group"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			out, err := evalPackageGroup(t, test.value, test.sources)
			if err != nil {
				t.Fatalf("evaluating: %v\n%s", err, out)
			}
			got, err := parsePackageList("group", out)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("packages = %v; want %v", got, test.want)
			}
		})
	}
}

func TestPackageGroupFunctionRefusesOtherValues(t *testing.T) {
	for value, want := range map[string]string{
		`"text"`:                       "it is neither a package nor a set of packages",
		`{ a.b = null; }`:              "a.b is neither a package nor a set of packages",
		`{ a = throw "broken here"; }`: "broken here",
	} {
		if out, err := evalPackageGroup(t, value, false); err == nil || !strings.Contains(out, want) {
			t.Fatalf("evaluating %s = %v, %q; want an error with %q", value, err, out, want)
		}
	}
}

func TestParsePackageListRefusesEmptyGroup(t *testing.T) {
	// Without packages, a run would only release a changelog.
	if _, err := parsePackageList("releases.x86_64-linux", "[]"); err == nil || !strings.Contains(err.Error(), "releases.x86_64-linux has no packages") {
		t.Fatalf("parsePackageList() error = %v; want one naming the group", err)
	}
}

func TestExpandPackages(t *testing.T) {
	captureHumanOutput(t)
	list := func(attribute string, sources bool) ([]flakePackage, error) {
		switch attribute {
		case "group":
			return []flakePackage{{path: "group.a", source: sources}, {path: "group.b"}}, nil
		case "broken":
			return nil, errors.New("evaluation failed")
		default:
			return []flakePackage{{path: attribute}}, nil
		}
	}
	got := expandPackages([]string{"one", "broken", "group"}, true, list)
	err := evaluationErrors(got)
	if err == nil || err.Error() != "evaluating broken: evaluation failed" {
		t.Fatalf("evaluationErrors() = %v; want one naming the broken attribute", err)
	}
	for index := range got {
		if failed := got[index].path == "broken"; failed != (got[index].err != nil) {
			t.Fatalf("%s error = %v", got[index].path, got[index].err)
		}
		got[index].err = nil
	}
	if want := []flakePackage{{path: "one"}, {path: "broken"}, {path: "group.a", source: true}, {path: "group.b"}}; !slices.Equal(got, want) {
		t.Fatalf("expandPackages() = %v; want %v", got, want)
	}
	if err := evaluationErrors(got); err != nil {
		t.Fatalf("evaluationErrors() = %v; want nil", err)
	}
}

func TestBuildPackages(t *testing.T) {
	captureHumanOutput(t)
	var got []string
	failure := errors.New("build failed")
	run := func(args ...string) error {
		got = args
		return failure
	}
	err := buildPackages([]flakePackage{{path: "group.a", source: true}, {path: "group.b"}}, run)
	if !errors.Is(err, failure) {
		t.Fatalf("buildPackages() error = %v; want the build's", err)
	}
	// Every output, as a release archives them all.
	want := []string{"build", "--no-link", "--keep-going", ".#group.a^*", ".#group.a.src", ".#group.b^*"}
	if !slices.Equal(got, want) {
		t.Fatalf("nix arguments = %q; want %q", got, want)
	}
}

func TestRunBuildPackagesSetsUpContainer(t *testing.T) {
	captureHumanOutput(t)
	home, _ := containerTestRepository(t)
	// A locked Git configuration fails the setup.
	if err := os.WriteFile(filepath.Join(home, ".gitconfig.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runBuildPackages([]string{"a"}); err == nil || !strings.Contains(err.Error(), "trusting container workspace") {
		t.Fatalf("runBuildPackages() error = %v; want the container setup's", err)
	}
}

func TestParseRunArgsBuild(t *testing.T) {
	cfg := config{}
	packages, mode := parseRunArgs(&cfg, []string{"--build", "releases.x86_64-linux"})
	if mode != runBuild || !slices.Equal(packages, []string{"releases.x86_64-linux"}) {
		t.Fatalf("parseRunArgs() = %q, %v; want the packages and build", packages, mode)
	}
}

func TestPreparePackagePublicationsOrdersByDependencies(t *testing.T) {
	captureHumanOutput(t)
	sources := map[string]string{}
	for name, manifest := range map[string]string{
		"group.cli":       `{"name":"cli","version":"1.2.3","optionalDependencies":{"cli-linux":"1.2.3"}}`,
		"group.cli-linux": `{"name":"cli-linux","version":"1.2.3"}`,
	} {
		sources[name] = t.TempDir()
		if err := os.WriteFile(filepath.Join(sources[name], "package.json"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set, err := preparePackagePublicationsWith(config{npmjsToken: "npm-token"}, releaseForgejo, parseReleaseTag("v1.2.3"), []string{"group.cli", "group.cli-linux"}, nil, func(pkg string) (nixSource, error) {
		return nixSource{root: sources[pkg]}, nil
	}, fakePackageCommandRunner{requireFunc: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close()
	var names []string
	for _, publication := range set.packages {
		names = append(names, publication.name)
	}
	if want := []string{"cli-linux", "cli"}; !slices.Equal(names, want) {
		t.Fatalf("publications = %q; want %q", names, want)
	}
}

func TestOrderPublications(t *testing.T) {
	captureHumanOutput(t)
	publication := func(kind packageKind, registry packageRegistry, name string, dependencies ...string) packagePublication {
		return packagePublication{kind: kind, registry: registry, name: name, manifestName: name, dependencies: dependencies}
	}
	names := func(publications []packagePublication) []string {
		var names []string
		for _, publication := range publications {
			names = append(names, string(publication.registry)+":"+publication.name)
		}
		return names
	}
	tests := []struct {
		name         string
		publications []packagePublication
		want         []string
	}{
		{
			// As a group's packages come, sorted by name.
			name: "platform packages go before the package that depends on them",
			publications: []packagePublication{
				publication(packageNPM, "one", "cli", "cli-linux", "cli-windows"),
				publication(packageNPM, "two", "cli", "cli-linux", "cli-windows"),
				publication(packageNPM, "one", "cli-linux"),
				publication(packageNPM, "two", "cli-linux"),
				publication(packageNPM, "one", "cli-windows"),
				publication(packageNPM, "two", "cli-windows"),
			},
			want: []string{"one:cli-linux", "two:cli-linux", "one:cli-windows", "one:cli", "two:cli-windows", "two:cli"},
		},
		{
			name: "order is kept without dependencies between them",
			publications: []packagePublication{
				publication(packageNPM, "one", "b", "react"),
				publication(packageNPM, "one", "a"),
			},
			want: []string{"one:b", "one:a"},
		},
		{
			name: "same name in another ecosystem",
			publications: []packagePublication{
				publication(packageNPM, "one", "b", "a"),
				publication(packageCargo, "one", "a"),
			},
			want: []string{"one:b", "one:a"},
		},
		{
			name: "cycle",
			publications: []packagePublication{
				publication(packageNPM, "one", "a", "b"),
				publication(packageNPM, "one", "b", "a"),
			},
			want: []string{"one:a", "one:b"},
		},
		{
			name: "package that depends on a cycle",
			publications: []packagePublication{
				publication(packageNPM, "one", "cli", "core"),
				publication(packageNPM, "one", "core", "plugin"),
				publication(packageNPM, "one", "plugin", "core"),
			},
			want: []string{"one:core", "one:cli", "one:plugin"},
		},
		{
			name: "cycle entered at a later package",
			publications: []packagePublication{
				publication(packageNPM, "one", "cli", "plugin"),
				publication(packageNPM, "one", "core", "plugin"),
				publication(packageNPM, "one", "plugin", "core"),
			},
			want: []string{"one:core", "one:plugin", "one:cli"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := names(orderPublications(test.publications)); !slices.Equal(got, test.want) {
				t.Fatalf("orderPublications() = %q; want %q", got, test.want)
			}
		})
	}
}
