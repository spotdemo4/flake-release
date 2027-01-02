package flakerelease

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRebar3DependenciesReadsTheTopLevelDeps(t *testing.T) {
	config := `%% A comment with a dot. And {deps, [fake]}.
{erl_opts, [debug_info, {d, 'MACRO', "a % string, with \" and ."}, {i, $"}]}.
{minimum_otp_vsn, "26.0"}.
{deps, [
    bare,
    {ranged, "~> 1.2"}, % trailing comment
    {renamed, "~> 0.4", {pkg, renamed_pkg}},
    {pkg_only, {pkg, other_pkg}},
    {from_git, {git, "https://example.com/x.git", {tag, "v1.0.0"}}},
    {'quoted', "1.0.0"}
]}.
{profiles, [{test, [{deps, [meck]}]}]}.
{overrides, [#{key => <<"bin">>, float => 1.5}]}.
`
	dependencies, err := rebar3Dependencies([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	type summary struct {
		app, pkg, text string
		bare           bool
	}
	var got []summary
	for _, dependency := range dependencies {
		got = append(got, summary{dependency.app, dependency.pkg, config[dependency.start:dependency.end], dependency.bare})
	}
	want := []summary{
		{"bare", "bare", "bare", true},
		{"ranged", "ranged", `{ranged, "~> 1.2"}`, false},
		{"renamed", "renamed_pkg", `{renamed, "~> 0.4", {pkg, renamed_pkg}}`, false},
		{"pkg_only", "other_pkg", `{pkg_only, {pkg, other_pkg}}`, false},
		{"from_git", "", `{from_git, {git, "https://example.com/x.git", {tag, "v1.0.0"}}}`, false},
		{"quoted", "quoted", `{'quoted', "1.0.0"}`, false},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("dependencies = %#v\nwant %#v", got, want)
	}
}

func TestRebar3DependenciesWithoutDeps(t *testing.T) {
	dependencies, err := rebar3Dependencies([]byte("{erl_opts, [debug_info]}.\n"))
	if err != nil || dependencies != nil {
		t.Fatalf("dependencies = %v, %v; want none", dependencies, err)
	}
}

func TestRebar3DependenciesRejectsMalformedConfig(t *testing.T) {
	for _, config := range []string{
		`{deps, [a, b]}`,
		`{deps, [a b]}.`,
		`{deps, "a"}.`,
		`{deps, [{"a", "1.0.0"}]}.`,
		`{deps, ["unterminated]}.`,
	} {
		if _, err := rebar3Dependencies([]byte(config)); err == nil {
			t.Errorf("rebar3Dependencies(%q) succeeded", config)
		}
	}
}

// testRebar3CheckoutRelease returns a release of rebar3 package b, staged in a temporary
// repository at b, whose rebar.config takes a from _checkouts, which links to ../../a, and
// gpb from Hex, and the path of its staged rebar.config. files are written to the
// repository too.
func testRebar3CheckoutRelease(t *testing.T, files map[string]string) (preparedRelease, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "b")
	writeTestFile(t, filepath.Join(dir, "rebar.config"), `{minimum_otp_vsn, "29"}.

%% a comes from _checkouts.
{deps, [{gpb, "~> 5.0.0"}, a]}.
`)
	writeTestFile(t, filepath.Join(dir, "src", "b.app.src"), "{application, b, [{vsn, \"1.0.0\"}]}.\n")
	writeTestFile(t, filepath.Join(root, "a", "src", "a.app.src"), "{application, a, [{vsn, \"1.0.3\"}]}.\n")
	for path, contents := range files {
		writeTestFile(t, filepath.Join(root, filepath.FromSlash(path)), contents)
	}
	if err := os.MkdirAll(filepath.Join(dir, "_checkouts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../a", filepath.Join(dir, "_checkouts", "a")); err != nil {
		t.Fatal(err)
	}
	publication := packagePublication{
		kind:         packageRebar3,
		registry:     registryHexPM,
		root:         root,
		source:       dir,
		dir:          dir,
		manifest:     filepath.Join(dir, "rebar.config"),
		manifestName: "b",
	}
	if err := readRebar3Dependencies(&publication); err != nil {
		t.Fatal(err)
	}
	return preparedRelease{
		releaseGroup: releaseGroup{tag: parseReleaseTag("b/v1.0.0")},
		publications: &packagePublicationSet{packages: []packagePublication{publication}},
	}, publication.manifest
}

func TestRebar3CheckoutDependenciesAreReadFromRebar3Config(t *testing.T) {
	release, _ := testRebar3CheckoutRelease(t, nil)
	publication := release.publicationList()[0]
	if !slices.Equal(publication.dependencies, []string{"a", "gpb"}) {
		t.Fatalf("dependencies = %v; want a and gpb", publication.dependencies)
	}
	if len(publication.pathDependencies) != 1 || publication.pathDependencies["a"] != "../a" {
		t.Fatalf("path dependencies = %v; want a from ../a", publication.pathDependencies)
	}
}

func TestRebar3CheckoutDependencyOnRebar3ReleaseIsPublishedFromHex(t *testing.T) {
	release, manifest := testRebar3CheckoutRelease(t, nil)
	prepared := []preparedRelease{release, testRebar3Release("a/v1.2.0", "a")}
	if err := resolvePathDependencies(prepared, 0, noReleasedTags(t)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	want := `{minimum_otp_vsn, "29"}.

%% a comes from _checkouts.
{deps, [{gpb, "~> 5.0.0"}, {a, ">= 1.2.0 and < 2.0.0"}]}.
`
	if string(data) != want {
		t.Fatalf("rewritten rebar.config = %s\nwant %s", data, want)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(manifest), "_checkouts")); !os.IsNotExist(err) {
		t.Fatalf("_checkouts is still staged: %v", err)
	}
	// The checkout's directory itself is left alone.
	if _, err := os.Stat(filepath.Join(filepath.Dir(manifest), "..", "a", "src", "a.app.src")); err != nil {
		t.Fatal(err)
	}

	// b is published after a.
	var published []string
	err = publishReleases(config{}, prepared, func(ready preparedRelease, _ func(packagePublication) []string) error {
		published = append(published, ready.tag.full)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(published, ","), "a/v1.2.0,b/v1.0.0"; got != want {
		t.Fatalf("published = %s; want %s", got, want)
	}
}

func TestRebar3CheckoutDependencyOnReleasedVersionIsPublishedFromHex(t *testing.T) {
	release, manifest := testRebar3CheckoutRelease(t, nil)
	if err := resolvePathDependencies([]preparedRelease{release}, 0, releasedTags("a/v1.0.2", "a/v1.0.3")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `{a, ">= 1.0.3 and < 2.0.0"}`) {
		t.Fatalf("rewritten rebar.config = %s; want a from hex.pm at 1.0.3", data)
	}
}

func TestRebar3CheckoutDependencyOnUnreleasedVersionIsRejected(t *testing.T) {
	release, _ := testRebar3CheckoutRelease(t, nil)
	err := resolvePathDependencies([]preparedRelease{release}, 0, releasedTags("a/v1.0.2"))
	if err == nil || !strings.Contains(err.Error(), `dependency a from path "../a" is at 1.0.3, which has no release tag`) {
		t.Fatalf("error = %v; want the unreleased checkout rejected", err)
	}
}

func TestRebar3CheckoutDependencyKeepsItsHexPackageName(t *testing.T) {
	release, manifest := testRebar3CheckoutRelease(t, map[string]string{
		"a/src/a.app.src": "{application, a, [{vsn, \"1.0.3\"}, {pkg_name, a_pkg}]}.\n",
	})
	publication := release.publicationList()[0]
	if !slices.Equal(publication.dependencies, []string{"a_pkg", "gpb"}) {
		t.Fatalf("dependencies = %v; want a's package a_pkg", publication.dependencies)
	}
	prepared := []preparedRelease{release, testRebar3Release("a/v1.2.0", "a_pkg")}
	if err := resolvePathDependencies(prepared, 0, noReleasedTags(t)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `{a, ">= 1.2.0 and < 2.0.0", {pkg, a_pkg}}`) {
		t.Fatalf("rewritten rebar.config = %s; want a from its package a_pkg", data)
	}
}

func TestRebar3CheckoutWithARequirementIsOnlyOrdered(t *testing.T) {
	release, manifest := testRebar3CheckoutRelease(t, map[string]string{
		"b/rebar.config": "{deps, [{a, \"~> 1.0\"}]}.\n",
	})
	publication := &release.publications.packages[0]
	if err := readRebar3Dependencies(publication); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(publication.dependencies, []string{"a"}) || publication.pathDependencies != nil {
		t.Fatalf("dependencies = %v, path dependencies = %v; want a from hex.pm only", publication.dependencies, publication.pathDependencies)
	}
	if err := resolvePathDependencies([]preparedRelease{release}, 0, noReleasedTags(t)); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(manifest); string(data) != "{deps, [{a, \"~> 1.0\"}]}.\n" {
		t.Fatalf("rebar.config = %s; want it unchanged", data)
	}
}

func TestRebar3CheckoutLinkingOutsideIsRejected(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "rebar.config"), "{deps, [a]}.\n")
	if err := os.MkdirAll(filepath.Join(dir, "_checkouts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/elsewhere/a", filepath.Join(dir, "_checkouts", "a")); err != nil {
		t.Fatal(err)
	}
	publication := packagePublication{kind: packageRebar3, dir: dir, manifest: filepath.Join(dir, "rebar.config")}
	err := readRebar3Dependencies(&publication)
	if err == nil || !strings.Contains(err.Error(), "links to the absolute path /elsewhere/a") {
		t.Fatalf("error = %v; want the absolute link rejected", err)
	}
}

func TestRebar3CheckoutDirectoryIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "rebar.config"), "{deps, [a]}.\n")
	// A directory in _checkouts, rather than a link to another package.
	writeTestFile(t, filepath.Join(dir, "_checkouts", "a", "src", "a.app.src"), "{application, a, [{vsn, \"1.0.0\"}]}.\n")
	publication := packagePublication{kind: packageRebar3, dir: dir, manifest: filepath.Join(dir, "rebar.config")}
	if err := readRebar3Dependencies(&publication); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(publication.dependencies, []string{"a"}) || publication.pathDependencies != nil {
		t.Fatalf("dependencies = %v, path dependencies = %v; want a from hex.pm only", publication.dependencies, publication.pathDependencies)
	}
}

func TestRebar3CheckoutDependencyKeepsItsAtomsValid(t *testing.T) {
	release, manifest := testRebar3CheckoutRelease(t, map[string]string{
		"b/rebar.config":  "{deps, ['a']}.\n",
		"a/src/a.app.src": "{application, a, [{vsn, \"1.0.3\"}, {pkg_name, \"Pkg\"}]}.\n",
	})
	publication := &release.publications.packages[0]
	if err := readRebar3Dependencies(publication); err != nil {
		t.Fatal(err)
	}
	prepared := []preparedRelease{release, testRebar3Release("a/v1.2.0", "Pkg")}
	if err := resolvePathDependencies(prepared, 0, noReleasedTags(t)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	// The quoted application as written, and the package quoted, as Pkg would be a variable.
	if want := "{deps, [{'a', \">= 1.2.0 and < 2.0.0\", {pkg, 'Pkg'}}]}.\n"; string(data) != want {
		t.Fatalf("rewritten rebar.config = %s; want %s", data, want)
	}
	if _, err := rebar3Dependencies(data); err != nil {
		t.Fatalf("the rewritten rebar.config can't be read again: %v", err)
	}
}

func TestErlangAtomLiteral(t *testing.T) {
	for name, want := range map[string]string{
		"gpb":    "gpb",
		"a_b@c1": "a_b@c1",
		"Pkg":    "'Pkg'",
		"1pkg":   "'1pkg'",
		"my-app": "'my-app'",
		"case":   "'case'",
		`it's`:   `'it\'s'`,
	} {
		if got := erlangAtomLiteral(name); got != want {
			t.Errorf("erlangAtomLiteral(%q) = %s; want %s", name, got, want)
		}
	}
}
