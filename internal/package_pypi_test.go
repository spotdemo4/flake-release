package flakerelease

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	testLinuxWheel   = "example-1.2.3-py3-none-manylinux2014_x86_64.whl"
	testMacWheel     = "example-1.2.3-py3-none-macosx_11_0_arm64.whl"
	testWindowsWheel = "example-1.2.3-py3-none-win_amd64.whl"
)

// preparePyPITestSource discovers and preflights the package in src for Forgejo, and for
// pypi.org too when cfg enables it. uv build writes a wheel, and every command that runs
// is recorded in commands.
func preparePyPITestSource(t *testing.T, cfg config, src nixSource, nixVersion string, commands *[]commandOptions) (*packagePublicationSet, error) {
	t.Helper()
	cfg.packageRegistryOwner = "owner"
	cfg.packageRegistryURL = firstNonEmpty(cfg.packageRegistryURL, "https://git.example")
	cfg.packageRegistryUsername = "actor"
	cfg.packageRegistryToken = "host-token"
	runner := fakePackageCommandRunner{
		requireFunc: func(string) error { return nil },
		runFunc: func(options commandOptions) error {
			*commands = append(*commands, options)
			if options.args[0] == "build" {
				outdir := options.args[slices.Index(options.args, "--out-dir")+1]
				writeTestWheel(t, filepath.Join(outdir, "example-1.2.3-py3-none-any.whl"), "example", "1.2.3")
			}
			return nil
		},
	}
	set, err := preparePackagePublicationsWith(cfg, releaseForgejo, parseReleaseTag("v1.2.3"), []string{"pkg"}, map[string]string{"pkg": nixVersion}, func(string) (nixSource, error) {
		return src, nil
	}, runner)
	if set != nil {
		t.Cleanup(set.Close)
	}
	return set, err
}

// artifactNames returns the file names of the distributions in a uv publish command.
func artifactNames(options commandOptions) []string {
	var names []string
	for _, arg := range options.args {
		if isPyPIDistribution(arg) {
			names = append(names, filepath.Base(arg))
		}
	}
	return names
}

func TestPrebuiltWheelsArePublishedTogether(t *testing.T) {
	root := t.TempDir()
	dist := filepath.Join(root, "dist")
	for _, name := range []string{testLinuxWheel, testWindowsWheel} {
		writeTestWheel(t, filepath.Join(dist, name), "example", "1.2.3")
	}
	// A derivation such as linkFarm links to wheels built by other derivations.
	linked := filepath.Join(t.TempDir(), "wheel")
	writeTestWheel(t, linked, "example", "1.2.3")
	if err := os.Symlink(linked, filepath.Join(dist, testMacWheel)); err != nil {
		t.Fatal(err)
	}
	// Only wheels at the source root are published.
	writeTestFile(t, filepath.Join(dist, "README.md"), "wheels")
	writeTestWheel(t, filepath.Join(dist, "nested", "other-1.2.3-py3-none-any.whl"), "other", "1.2.3")

	var commands []commandOptions
	set, err := preparePyPITestSource(t, config{pypiToken: "pypi-token"}, nixSource{root: root, subdir: "dist"}, "1.2.3", &commands)
	if err != nil {
		t.Fatal(err)
	}
	if set == nil || len(set.packages) != 2 || set.packages[0].registry != registryHost || set.packages[1].registry != registryPyPI {
		t.Fatalf("prepared packages = %#v; want one for Forgejo and one for pypi.org", set)
	}
	for index := range set.packages {
		publication := &set.packages[index]
		if publication.name != "example" || publication.version != "1.2.3" {
			t.Errorf("identity = %s@%s; want example@1.2.3", publication.name, publication.version)
		}
		if err := publication.publish(set); err != nil {
			t.Fatal(err)
		}
	}

	if len(commands) != 4 {
		t.Fatalf("commands = %v; want a check and an upload for each registry, without a build", commands)
	}
	want := []string{testMacWheel, testLinuxWheel, testWindowsWheel}
	for index, options := range commands {
		if options.name != "uv" || options.args[0] != "publish" || slices.Contains(options.args, "--dry-run") != (index < 2) {
			t.Errorf("command %d = %s %q; want uv publish, with --dry-run for the checks", index, options.name, options.args)
		}
		if got := artifactNames(options); !slices.Equal(got, want) {
			t.Errorf("command %d distributions = %q; want %q", index, got, want)
		}
	}
}

func TestPrebuiltWheelsMustMatch(t *testing.T) {
	for _, test := range []struct {
		name       string
		linux      [2]string
		windows    [2]string
		nixVersion string
		want       string
	}{
		{"name", [2]string{"example", "1.2.3"}, [2]string{"other", "1.2.3"}, "1.2.3", `name "other" does not match package name "example"`},
		{"version", [2]string{"example", "1.2.3"}, [2]string{"example", "1.2.4"}, "1.2.3", `version "1.2.4" does not match package version "1.2.3"`},
		{"release tag", [2]string{"example", "1.2.4"}, [2]string{"example", "1.2.4"}, "", `version "1.2.4" does not match git tag "1.2.3"`},
		{"nix package", [2]string{"example", "1.2.3"}, [2]string{"example", "1.2.3"}, "1.2.4", `does not match nix package pkg version "1.2.4"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := t.TempDir()
			writeTestWheel(t, filepath.Join(source, testLinuxWheel), test.linux[0], test.linux[1])
			writeTestWheel(t, filepath.Join(source, testWindowsWheel), test.windows[0], test.windows[1])
			var commands []commandOptions
			_, err := preparePyPITestSource(t, config{}, nixSource{root: source}, test.nixVersion, &commands)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v; want %q", err, test.want)
			}
		})
	}
}

func TestPrebuiltWheelsRerunUploadsOnlyMissing(t *testing.T) {
	server := useRegistryServer(t, map[string]string{
		"/api/packages/owner/pypi/simple/example": `<a href="/1">` + testLinuxWheel + `</a>`,
	})
	source := t.TempDir()
	for _, name := range []string{testLinuxWheel, testMacWheel, testWindowsWheel} {
		writeTestWheel(t, filepath.Join(source, name), "example", "1.2.3")
	}
	var commands []commandOptions
	set, err := preparePyPITestSource(t, config{packageRegistryURL: server.URL}, nixSource{root: source}, "1.2.3", &commands)
	if err != nil {
		t.Fatal(err)
	}
	if err := set.checkRegistries(); err != nil {
		t.Fatal(err)
	}
	if err := set.publish(); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 2 {
		t.Fatalf("commands = %v; want a check and an upload", commands)
	}
	if got, want := artifactNames(commands[1]), []string{testMacWheel, testWindowsWheel}; !slices.Equal(got, want) {
		t.Fatalf("uploaded %q; want %q", got, want)
	}
}

func TestPyProjectTakesPrecedenceOverWheels(t *testing.T) {
	source := t.TempDir()
	writeTestFile(t, filepath.Join(source, "pyproject.toml"), "[build-system]\nrequires = []\n")
	writeTestWheel(t, filepath.Join(source, "vendored-9.9.9-py3-none-any.whl"), "vendored", "9.9.9")
	var commands []commandOptions
	set, err := preparePyPITestSource(t, config{}, nixSource{root: source}, "1.2.3", &commands)
	if err != nil {
		t.Fatal(err)
	}
	if set == nil || len(set.packages) != 1 || filepath.Base(set.packages[0].manifest) != "pyproject.toml" {
		t.Fatalf("prepared packages = %#v; want one from pyproject.toml", set)
	}
	if len(commands) != 2 || commands[0].args[0] != "build" {
		t.Fatalf("commands = %v; want a build and a check", commands)
	}
	if got, want := artifactNames(commands[1]), []string{"example-1.2.3-py3-none-any.whl"}; !slices.Equal(got, want) {
		t.Fatalf("distributions = %q; want only the built %q", got, want)
	}
}

func TestPrivatePrebuiltWheelsAreOnlySkippedForPyPIOrg(t *testing.T) {
	source := t.TempDir()
	for _, name := range []string{testLinuxWheel, testWindowsWheel} {
		writeTestWheelMetadata(t, filepath.Join(source, name), "Metadata-Version: 2.4\nName: example\nVersion: 1.2.3\nClassifier: Private :: Do Not Upload\n\n")
	}
	var commands []commandOptions
	set, err := preparePyPITestSource(t, config{pypiToken: "pypi-token"}, nixSource{root: source}, "1.2.3", &commands)
	if err != nil {
		t.Fatal(err)
	}
	if set == nil || len(set.packages) != 1 || set.packages[0].registry != registryHost {
		t.Fatalf("prepared packages = %#v; want only Forgejo's", set)
	}
}
