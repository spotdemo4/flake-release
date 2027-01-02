package flakerelease

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v6"
)

type recordingReleaseClient struct {
	createCalls int
	createdTag  string
	createErr   error
}

func (client *recordingReleaseClient) createRelease(tag string, _ string) (bool, error) {
	client.createCalls++
	client.createdTag = tag
	return client.createErr == nil, client.createErr
}

func (*recordingReleaseClient) uploadAsset(_ string, _ string) error {
	return nil
}

func (*recordingReleaseClient) addReleaseLinks(_ string, _ []releaseLink) error {
	return nil
}

func (*recordingReleaseClient) cleanupAssets(_ releaseTag, _ int) ([]releaseTag, error) {
	return nil, nil
}

func TestRunHelp(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("DOCKER", "")
	t.Setenv("GITHUB_TOKEN", "")

	if err := Run([]string{"--help"}); err != nil {
		t.Fatal(err)
	}
}

func TestRunContainerHelp(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	t.Setenv("DOCKER", "true")
	t.Setenv("CI", "true")
	t.Setenv("HOME", filepath.Join(dir, "missing-home"))
	t.Setenv("TMPDIR", filepath.Join(dir, "missing-temp"))
	t.Setenv("PATH", dir)
	if err := Run([]string{"--help"}); err != nil {
		t.Fatal(err)
	}
}

func TestRunContainerSetupFailure(t *testing.T) {
	home, _ := containerTestRepository(t)
	t.Setenv("DELETE_OLD_RELEASE_ARTIFACTS", "")
	if err := os.WriteFile(filepath.Join(home, ".gitconfig.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(nil); err == nil || !strings.Contains(err.Error(), "trusting container workspace") {
		t.Fatalf("Run() error = %v; want container setup failure before release preparation", err)
	}
}

func TestRunRejectsInvalidArtifactRetention(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("DOCKER", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("DELETE_OLD_RELEASE_ARTIFACTS", "-2")
	chdir(t, t.TempDir())
	if err := Run(nil); err == nil || !strings.Contains(err.Error(), "DELETE_OLD_RELEASE_ARTIFACTS") {
		t.Fatalf("Run() error = %v; want retention validation before repository access", err)
	}
	if err := Run([]string{"--help"}); err != nil {
		t.Fatalf("Run(--help) error = %v", err)
	}
}

func TestConfigFromEnvBundleAppImage(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "empty", want: false},
		{name: "false", value: "false", want: false},
		{name: "true", value: "true", want: true},
		{name: "one", value: "1", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("BUNDLE_APPIMAGE", test.value)
			if got := configFromEnv().bundleAppImage; got != test.want {
				t.Fatalf("configFromEnv().bundleAppImage = %t; want %t", got, test.want)
			}
		})
	}
}

func TestConfigFromEnvDryRun(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "empty", want: false},
		{name: "false", value: "false", want: false},
		{name: "true", value: "true", want: true},
		{name: "one", value: "1", want: true},
		{name: "yes", value: "YES", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("DRY_RUN", test.value)
			if got := configFromEnv().dryRun; got != test.want {
				t.Fatalf("configFromEnv().dryRun = %t; want %t", got, test.want)
			}
		})
	}
}

func TestConfigFromEnvContainerRegistry(t *testing.T) {
	for _, test := range []struct {
		name       string
		current    string
		deprecated string
		want       string
	}{
		{name: "empty"},
		{name: "current", current: "registry.example.com", want: "registry.example.com"},
		{name: "deprecated fallback", deprecated: "ghcr.io", want: "ghcr.io"},
		{name: "current wins", current: "registry.example.com", deprecated: "ghcr.io", want: "registry.example.com"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("CONTAINER_REGISTRY", test.current)
			t.Setenv("CONTAINER_REGISTRY_USERNAME", test.current)
			t.Setenv("CONTAINER_REGISTRY_PASSWORD", test.current)
			t.Setenv("REGISTRY", test.deprecated)
			t.Setenv("REGISTRY_USERNAME", test.deprecated)
			t.Setenv("REGISTRY_PASSWORD", test.deprecated)
			cfg := configFromEnv()
			if cfg.containerRegistry != test.want || cfg.containerRegistryUsername != test.want || cfg.containerRegistryPassword != test.want {
				t.Fatalf("container registry config = %q, %q, %q; want %q", cfg.containerRegistry, cfg.containerRegistryUsername, cfg.containerRegistryPassword, test.want)
			}
		})
	}
}

func TestConfigFromEnvGitVariables(t *testing.T) {
	for _, test := range []struct {
		name     string
		current  string
		fallback string
		actions  string
		want     string
	}{
		{name: "empty"},
		{name: "current", current: "current", want: "current"},
		{name: "actions fallback", fallback: "fallback", actions: "true", want: "fallback"},
		{name: "deprecated fallback", fallback: "fallback", want: "fallback"},
		{name: "current wins", current: "current", fallback: "fallback", actions: "true", want: "current"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GITHUB_ACTIONS", test.actions)
			t.Setenv("GITEA_ACTIONS", "")
			t.Setenv("FORGEJO_ACTIONS", "")
			for _, name := range []string{"REPOSITORY", "SERVER_URL", "ACTOR", "TOKEN"} {
				t.Setenv("GIT_"+name, test.current)
				t.Setenv("GITHUB_"+name, test.fallback)
			}
			cfg := configFromEnv()
			if cfg.gitRepository != test.want || cfg.gitServerURL != test.want || cfg.gitActor != test.want || cfg.gitToken != test.want {
				t.Fatalf("git config = %q, %q, %q, %q; want %q", cfg.gitRepository, cfg.gitServerURL, cfg.gitActor, cfg.gitToken, test.want)
			}
		})
	}
}

func TestDefaultContainerRegistry(t *testing.T) {
	for _, test := range []struct {
		name      string
		provider  releaseProvider
		serverURL string
		want      string
	}{
		{name: "github", provider: releaseGitHub, serverURL: "https://github.com", want: "ghcr.io"},
		{name: "forgejo", provider: releaseForgejo, serverURL: "https://trev.zip/", want: "trev.zip"},
		{name: "gitea port", provider: releaseGitea, serverURL: "http://gitea.example.com:3000", want: "gitea.example.com:3000"},
		{name: "empty", provider: releaseForgejo},
		{name: "invalid", provider: releaseForgejo, serverURL: "://bad"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := defaultContainerRegistry(test.provider, test.serverURL); got != test.want {
				t.Fatalf("defaultContainerRegistry(%q, %q) = %q; want %q", test.provider, test.serverURL, got, test.want)
			}
		})
	}
}

func TestParseRunArgsBundleAppImage(t *testing.T) {
	cfg := config{}
	packages, mode := parseRunArgs(&cfg, []string{"packages.one", "--bundle-appimage", "packages.two"})
	if mode != runRelease {
		t.Fatalf("parseRunArgs() mode = %v; want release", mode)
	}
	if !cfg.bundleAppImage {
		t.Fatal("parseRunArgs() did not enable AppImage bundling")
	}
	if len(packages) != 2 || packages[0] != "packages.one" || packages[1] != "packages.two" {
		t.Fatalf("parseRunArgs() packages = %q; want [packages.one packages.two]", packages)
	}
}

func TestReleaseTagHintUsesExactTagEvent(t *testing.T) {
	t.Setenv("TAG", "")
	t.Setenv("GITHUB_REF_NAME", "packages/api/v1.2.3")
	t.Setenv("GITHUB_REF", "refs/tags/packages/api/v1.2.3")

	got, fromCI, err := releaseTagHint()
	if err != nil {
		t.Fatal(err)
	}
	if got != "packages/api/v1.2.3" || !fromCI {
		t.Fatalf("releaseTagHint() = %q, %t; want exact event tag", got, fromCI)
	}
}

func TestReleaseTagHintPrefersTag(t *testing.T) {
	t.Setenv("TAG", "v2.0.0")
	t.Setenv("GITHUB_REF_NAME", "main")
	t.Setenv("GITHUB_REF", "refs/heads/main")

	got, fromCI, err := releaseTagHint()
	if err != nil {
		t.Fatal(err)
	}
	if got != "v2.0.0" || fromCI {
		t.Fatalf("releaseTagHint() = %q, %t; want TAG", got, fromCI)
	}
}

func TestReleaseTagHintIgnoresNonTagEvents(t *testing.T) {
	for _, test := range []struct {
		name    string
		refName string
		ref     string
	}{
		{name: "branch", refName: "main", ref: "refs/heads/main"},
		{name: "pull request", refName: "1/merge", ref: "refs/pull/1/merge"},
		{name: "unset"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TAG", "")
			t.Setenv("GITHUB_REF_NAME", test.refName)
			t.Setenv("GITHUB_REF", test.ref)
			got, _, err := releaseTagHint()
			if err != nil {
				t.Fatal(err)
			}
			if got != "" {
				t.Fatalf("releaseTagHint() = %q; want no hint", got)
			}
		})
	}
}

func TestReleaseTagHintRejectsInexactTagEvents(t *testing.T) {
	for _, test := range []struct {
		name    string
		refName string
		ref     string
	}{
		{name: "mismatch", refName: "v1.2.3", ref: "refs/tags/v1.2.4"},
		{name: "missing name", ref: "refs/tags/v1.2.3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TAG", "")
			t.Setenv("GITHUB_REF_NAME", test.refName)
			t.Setenv("GITHUB_REF", test.ref)
			if _, _, err := releaseTagHint(); err == nil {
				t.Fatal("releaseTagHint() returned nil error")
			}
		})
	}
}

func TestReleaseGroupsUsesLatestTagForChangelogOnlyRelease(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGitRepository(repo)
	commit := commitGitTestFile(t, repo, dir, "release")
	createGitTestTag(t, repo, "v1.2.3", commit)
	chdir(t, dir)

	groups, err := releaseGroups(true, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].tag.full != "v1.2.3" || len(groups[0].packages) != 0 {
		t.Fatalf("releaseGroups() = %+v; want changelog-only release for latest tag", groups)
	}

	hint := tagHint{tag: parseReleaseTag("packages/api/v2.0.0")}
	groups, err = releaseGroups(true, nil, &hint, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].tag.full != hint.tag.full {
		t.Fatalf("releaseGroups() = %+v; want changelog-only release for hint", groups)
	}
}

func TestReleaseGroupsRejectsRunWithoutMatchingTags(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGitRepository(repo)
	commit := commitGitTestFile(t, repo, dir, "release")
	createGitTestTag(t, repo, "v1.2.3", commit)
	chdir(t, dir)

	plans := []releasePackagePlan{{pkg: "packages.default", pname: "app", version: "1.2.4"}}
	if _, err := releaseGroups(false, plans, nil, nil); err == nil || !strings.Contains(err.Error(), "no releasable package outputs") {
		t.Fatalf("releaseGroups() error = %v; want no releasable outputs", err)
	}

	plans[0].version = "1.2.3"
	groups, err := releaseGroups(false, plans, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].tag.full != "v1.2.3" {
		t.Fatalf("releaseGroups() = %+v; want v1.2.3", groups)
	}
}

func TestReleaseGroupsAllowsUnscopedCITagThatTagsNoPackage(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGitRepository(repo)
	first := commitGitTestFile(t, repo, dir, "first")
	createGitTestTag(t, repo, "server/v1.0.0", first)
	second := commitGitTestFile(t, repo, dir, "second")
	for _, name := range []string{"v4.3.3", "web/v3.2.3"} {
		createGitTestTag(t, repo, name, second)
	}
	chdir(t, dir)

	server := releasePackagePlan{pkg: "packages.server", pname: "server", version: "1.0.0"}
	cli := releasePackagePlan{pkg: "packages.cli", pname: "cli", version: "2.0.0"}
	tool := releasePackagePlan{pkg: "packages.tool", pname: "tool"}
	sources := map[string]string{"packages.server": "server", "packages.cli": "cli"}
	sourcePath := func(plan releasePackagePlan) string { return sources[plan.pkg] }
	hint := func(name string, fromCI bool) *tagHint {
		t.Helper()
		hint, err := newTagHint(name, fromCI)
		if err != nil {
			t.Fatal(err)
		}
		return hint
	}

	groups, err := releaseGroups(false, []releasePackagePlan{server, cli}, hint("v4.3.3", true), sourcePath)
	if err != nil {
		t.Fatalf("releaseGroups() error = %v; want nothing to release", err)
	}
	if len(groups) != 0 {
		t.Fatalf("releaseGroups() = %+v; want no groups", groups)
	}

	for _, test := range []struct {
		name  string
		plans []releasePackagePlan
		hint  *tagHint
	}{
		{name: "package without version", plans: []releasePackagePlan{server, tool}, hint: hint("v4.3.3", true)},
		{name: "no packages", hint: hint("v4.3.3", true)},
		{name: "TAG", plans: []releasePackagePlan{server, cli}, hint: hint("v4.3.3", false)},
		{name: "scoped CI tag", plans: []releasePackagePlan{server, cli}, hint: hint("web/v3.2.3", true)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := releaseGroups(false, test.plans, test.hint, sourcePath); err == nil || !strings.Contains(err.Error(), "no releasable package outputs") {
				t.Fatalf("releaseGroups() error = %v; want no releasable outputs", err)
			}
		})
	}
}

func TestReleaseSessionRejectsRunWithoutOutputs(t *testing.T) {
	client := &recordingReleaseClient{}
	session := releaseSession{client: client, tag: parseReleaseTag("v1.0.0")}

	if err := session.requireOutput(); err == nil {
		t.Fatal("release session returned no error without outputs")
	}
	if client.createCalls != 0 {
		t.Fatalf("release creation calls = %d; want 0", client.createCalls)
	}
}

func TestReleaseSessionCreatesReleaseOnce(t *testing.T) {
	client := &recordingReleaseClient{}
	session := releaseSession{client: client, tag: parseReleaseTag("packages/cli/v1.0.0")}

	if err := session.ensureRelease(); err != nil {
		t.Fatal(err)
	}
	if err := session.ensureRelease(); err != nil {
		t.Fatal(err)
	}

	if err := session.requireOutput(); err != nil {
		t.Fatal(err)
	}
	if client.createCalls != 1 {
		t.Fatalf("release creation calls = %d; want 1", client.createCalls)
	}
	if client.createdTag != "packages/cli/v1.0.0" {
		t.Fatalf("release tag = %q; want full scoped tag", client.createdTag)
	}
	if !session.created {
		t.Fatal("release session did not record the created release")
	}
}

func TestReleaseSessionPropagatesCreationFailure(t *testing.T) {
	client := &recordingReleaseClient{createErr: errors.New("unauthorized")}
	session := releaseSession{client: client, tag: parseReleaseTag("v1.0.0")}

	if err := session.ensureRelease(); err == nil {
		t.Fatal("ensureRelease() returned nil error")
	}
	if client.createCalls != 1 {
		t.Fatalf("release creation calls = %d; want 1", client.createCalls)
	}
	if err := session.requireOutput(); err == nil {
		t.Fatal("requireOutput() returned nil after release creation failure")
	}
	if session.created {
		t.Fatal("failed release creation was recorded as successful")
	}
}

func TestReleaseSessionDryRunRecordsOutputWithoutCreatingRelease(t *testing.T) {
	client := &recordingReleaseClient{}
	session := releaseSession{cfg: config{dryRun: true}, client: client, tag: parseReleaseTag("v1.0.0")}

	if err := session.ensureRelease(); err != nil {
		t.Fatal(err)
	}

	if err := session.requireOutput(); err != nil {
		t.Fatal(err)
	}
	if client.createCalls != 0 {
		t.Fatalf("release creation calls = %d; want 0", client.createCalls)
	}
	if session.created {
		t.Fatal("dry-run release session recorded a created release")
	}
}

func TestResolvePackagesInsertsSystemWhenMissing(t *testing.T) {
	captureHumanOutput(t)
	existing := map[string]bool{
		"packages.x86_64-linux.server.x86_64-unknown-linux-musl": true,
		"packages.x86_64-linux.default":                          true,
		"default":                                                true,
		"packages.found.here":                                    true,
		"packages.x86_64-linux.found.here":                       true,
	}
	var checked []string
	exists := func(pkg string) bool {
		checked = append(checked, pkg)
		return existing[pkg]
	}
	lookups := 0
	system := cachedNixSystem(func() (string, error) {
		lookups++
		return "x86_64-linux", nil
	})

	got := resolvePackages([]string{
		"packages.server.x86_64-unknown-linux-musl",
		"packages.x86_64-linux.default",
		"default",
		"packages.found.here",
		"packages.x86_64-linux.missing",
		"packages.missing",
	}, exists, system)
	want := []string{
		"packages.x86_64-linux.server.x86_64-unknown-linux-musl",
		"packages.x86_64-linux.default",
		"default",
		"packages.found.here",
		"packages.x86_64-linux.missing",
		"packages.missing",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("resolvePackages() = %#v; want %#v", got, want)
	}
	if lookups != 1 {
		t.Fatalf("system lookups = %d; want 1", lookups)
	}
	wantChecked := []string{
		"packages.server.x86_64-unknown-linux-musl",
		"packages.x86_64-linux.server.x86_64-unknown-linux-musl",
		"packages.x86_64-linux.default",
		"packages.found.here",
		"packages.x86_64-linux.missing",
		"packages.missing",
		"packages.x86_64-linux.missing",
	}
	if !slices.Equal(checked, wantChecked) {
		t.Fatalf("checked = %#v; want %#v", checked, wantChecked)
	}
}

func TestResolvePackagesKeepsPackageWhenSystemUnavailable(t *testing.T) {
	captureHumanOutput(t)
	got := resolvePackages([]string{"packages.server"}, func(string) bool { return false }, func() (string, error) {
		return "", errors.New("no system")
	})
	if !slices.Equal(got, []string{"packages.server"}) {
		t.Fatalf("resolvePackages() = %#v; want unchanged package", got)
	}
}

func TestDefaultPackagesSelectsDefaultPackage(t *testing.T) {
	captureHumanOutput(t)
	var checked []string
	got, err := defaultPackages(func() (string, error) {
		return "x86_64-linux", nil
	}, func(system string) (bool, error) {
		checked = append(checked, system)
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"packages.x86_64-linux.default"}) {
		t.Fatalf("defaultPackages() = %#v; want current system default", got)
	}
	if !slices.Equal(checked, []string{"x86_64-linux"}) {
		t.Fatalf("checked systems = %#v; want current system", checked)
	}
}

func TestDefaultPackagesReturnsNothingWithoutPackages(t *testing.T) {
	captureHumanOutput(t)
	got, err := defaultPackages(func() (string, error) {
		return "x86_64-linux", nil
	}, func(string) (bool, error) {
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("defaultPackages() = %#v; want no packages", got)
	}
}

func TestDefaultPackagesPropagatesErrors(t *testing.T) {
	captureHumanOutput(t)
	if _, err := defaultPackages(func() (string, error) {
		return "", errors.New("no system")
	}, func(string) (bool, error) {
		t.Fatal("packages checked without a system")
		return false, nil
	}); err == nil {
		t.Fatal("defaultPackages() returned nil error without a system")
	}
	if _, err := defaultPackages(func() (string, error) {
		return "x86_64-linux", nil
	}, func(string) (bool, error) {
		return false, errors.New("evaluation failed")
	}); err == nil {
		t.Fatal("defaultPackages() returned nil error after evaluation failure")
	}
}

func TestPrepareReleasePackagesKeepsEvaluationFailuresAndSkipsAliases(t *testing.T) {
	output := captureHumanOutput(t)
	plans := prepareReleasePackagesWith([]flakePackage{{path: "group", err: errors.New("evaluating group: not a package")}, {path: "broken"}, {path: "valid"}, {path: "alias"}}, func(pkg string) (releasePackagePlan, error) {
		switch pkg {
		case "broken":
			return releasePackagePlan{}, errors.New("attribute unavailable")
		case "valid":
			return releasePackagePlan{
				pkg:              pkg,
				storePath:        "/nix/store/valid",
				pname:            "example",
				version:          "1.2.3",
				mainProgram:      "example",
				platform:         platform{OS: "linux", Arch: "amd64"},
				imageName:        "example",
				imageTag:         "1.2.3",
				releaseNamespace: "example",
			}, nil
		case "alias":
			return releasePackagePlan{pkg: pkg, storePath: "/nix/store/valid"}, nil
		default:
			return releasePackagePlan{}, errors.New("unexpected package")
		}
	})
	if len(plans) != 3 || plans[0].pkg != "group" || plans[0].err == nil || plans[1].pkg != "broken" || plans[1].err == nil || plans[2].pkg != "valid" || plans[2].err != nil {
		t.Fatalf("prepareReleasePackagesWith() = %#v; want group and broken with errors, and valid", plans)
	}

	want := "\nEvaluating packages\n" +
		"  group\n" +
		"    warning: evaluating group: not a package\n" +
		"  broken\n" +
		"    warning: evaluating broken: attribute unavailable\n" +
		"  valid\n" +
		"    path: /nix/store/valid\n" +
		"    pname: example\n" +
		"    version: 1.2.3\n" +
		"    main program: example\n" +
		"    platform: linux/amd64\n" +
		"    image name: example\n" +
		"    image tag: 1.2.3\n" +
		"    release namespace: example\n" +
		"  alias\n" +
		"    same store path as valid; skipping duplicate\n"
	if got := output.String(); got != want {
		t.Fatalf("output = %q; want %q", got, want)
	}
}

func TestPrepareReleasePackagesDeduplicatesEmptyStorePaths(t *testing.T) {
	captureHumanOutput(t)
	plans := prepareReleasePackagesWith([]flakePackage{{path: "first"}, {path: "second"}}, func(pkg string) (releasePackagePlan, error) {
		return releasePackagePlan{pkg: pkg}, nil
	})
	if len(plans) != 1 || plans[0].pkg != "first" {
		t.Fatalf("prepareReleasePackagesWith() = %#v; want only first package", plans)
	}
}

func TestPrepareReleaseImagesReportsBuildFailureOnce(t *testing.T) {
	output := captureHumanOutput(t)
	packages := []releasePackagePlan{{
		pkg:       "images.example",
		storePath: "/nix/store/example.tar.gz",
		version:   "1.2.3",
		platform:  platform{OS: "linux", Arch: "amd64"},
		imageName: "example",
		imageTag:  "1.2.3",
	}}

	root, err := prepareReleaseImagesWith(parseReleaseTag("v1.2.3"), releaseTier{packages: packages}, func(pkg string, outLink string) error {
		if pkg != "images.example" || outLink == "" {
			t.Fatalf("build(%q, %q) called with unexpected arguments", pkg, outLink)
		}
		return errors.New("builder failed")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer deletePath(root)
	if packages[0].imageBuildErr == nil {
		t.Fatal("image build error was not retained")
	}

	want := "\nPreparing container images\n" +
		"  images.example\n" +
		"    building linked Nix output\n" +
		"    warning: image preparation failed: builder failed\n"
	if got := output.String(); got != want {
		t.Fatalf("output = %q; want %q", got, want)
	}
}

func TestPrepareReleaseImagesLabelsCrossTier(t *testing.T) {
	output := captureHumanOutput(t)
	packages := []releasePackagePlan{{
		pkg:       "images.arm",
		version:   "1.2.3",
		platform:  platform{OS: "linux", Arch: "arm64"},
		imageName: "example",
		imageTag:  "1.2.3",
	}}

	root, err := prepareReleaseImagesWith(parseReleaseTag("v1.2.3"), releaseTier{distance: 1, packages: packages}, func(string, string) error {
		return errors.New("builder failed")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer deletePath(root)

	if got := output.String(); !strings.HasPrefix(got, "\nPreparing container images (cross-arch)\n") {
		t.Fatalf("output = %q; want cross-arch section", got)
	}
}

func TestPlatformDistance(t *testing.T) {
	runner := platform{OS: "linux", Arch: "amd64"}
	for _, test := range []struct {
		name   string
		target platform
		want   int
	}{
		{name: "native", target: platform{OS: "linux", Arch: "amd64"}, want: 0},
		{name: "unknown", target: platform{}, want: 0},
		{name: "unknown arch", target: platform{OS: "linux"}, want: 0},
		{name: "cross arch", target: platform{OS: "linux", Arch: "arm64"}, want: 1},
		{name: "cross os", target: platform{OS: "windows", Arch: "amd64"}, want: 2},
		{name: "cross os and arch", target: platform{OS: "darwin", Arch: "arm64"}, want: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := platformDistance(test.target, runner); got != test.want {
				t.Fatalf("platformDistance(%v) = %d; want %d", test.target, got, test.want)
			}
		})
	}
}

func TestReleaseTiersOrdersCrossPlatformsLast(t *testing.T) {
	runner := platform{OS: "linux", Arch: "amd64"}
	packages := []releasePackagePlan{
		{pkg: "darwin-arm64", platform: platform{OS: "darwin", Arch: "arm64"}},
		{pkg: "linux-arm64-image", platform: platform{OS: "linux", Arch: "arm64"}, imageName: "app"},
		{pkg: "windows-amd64", platform: platform{OS: "windows", Arch: "amd64"}},
		{pkg: "linux-amd64", platform: platform{OS: "linux", Arch: "amd64"}},
		{pkg: "linux-arm64", platform: platform{OS: "linux", Arch: "arm64"}},
		{pkg: "linux-amd64-image", platform: platform{OS: "linux", Arch: "amd64"}, imageName: "app"},
	}

	var got [][]string
	var distances []int
	for _, tier := range releaseTiers(packages, runner) {
		distances = append(distances, tier.distance)
		var names []string
		for _, pkg := range tier.packages {
			names = append(names, pkg.pkg)
		}
		got = append(got, names)
	}

	want := [][]string{
		{"linux-amd64", "linux-amd64-image"},
		{"linux-arm64-image", "linux-arm64"},
		{"windows-amd64"},
		{"darwin-arm64"},
	}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(distances, []int{0, 1, 2, 3}) {
		t.Fatalf("releaseTiers() = %v %v; want %v [0 1 2 3]", got, distances, want)
	}
}

func TestValidateReleaseImageDestinationsChecksUnbuiltImages(t *testing.T) {
	tag := parseReleaseTag("v1.2.3")
	packages := []releasePackagePlan{
		{pkg: "packages.archive", version: "1.2.3", platform: platform{OS: "linux", Arch: "amd64"}},
		{pkg: "packages.image", version: "1.2.3", platform: platform{OS: "linux", Arch: "arm64"}, imageName: "app", imageTag: "1.2.3"},
	}
	if err := validateReleaseImageDestinations(config{}, "owner/repo", tag, packages); err == nil {
		t.Fatal("missing container registry was accepted for an unbuilt cross-arch image")
	}
	if err := validateReleaseImageDestinations(config{}, "owner/repo", tag, packages[:1]); err != nil {
		t.Fatalf("archive-only release required container registry: %v", err)
	}
}

func TestArtifactMatchingUsesItsOwnVersion(t *testing.T) {
	tag := parseReleaseTag("packages/api/v1.2.3")
	if packageVersionMatchesReleaseTag("0.9.0", tag) {
		t.Fatal("mismatched archive version matched release tag")
	}
	if imageTagMatchesReleaseTag("latest", tag) {
		t.Fatal("mismatched image tag matched release tag")
	}
	if !packageMatchesReleaseTag("0.9.0", "1.2.3", tag) {
		t.Fatal("matching image tag was not recognized for image classification")
	}
	if !packageMatchesReleaseTag("1.2.3", "latest", tag) {
		t.Fatal("matching package version was not recognized for image classification")
	}
}

func TestReleasePackageSkipsImageWithMismatchedImageTag(t *testing.T) {
	created := false
	images := false
	pkg := releasePackagePlan{
		pkg:       "packages.image",
		storePath: "/nix/store/image.tar.gz",
		version:   "1.2.3",
		imageName: "owner/app",
		imageTag:  "latest",
		image:     true,
	}
	if err := releasePackage(config{}, "owner/repo", nil, parseReleaseTag("v1.2.3"), pkg, func() error {
		created = true
		return nil
	}, &images); err != nil {
		t.Fatal(err)
	}
	if created || images {
		t.Fatal("mismatched image tag reached release side effects")
	}
}

func TestPublishableImagePathRequiresKnownImageOutput(t *testing.T) {
	dir := t.TempDir()
	layered := filepath.Join(dir, "image.tar.gz")
	streamed := filepath.Join(dir, "stream-image")
	archive := filepath.Join(dir, "package.zip")
	if err := os.WriteFile(layered, []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(streamed, []byte("image"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !publishableImagePath(layered) {
		t.Fatal("buildLayeredImage output was not classified as an image")
	}
	if !publishableImagePath(streamed) {
		t.Fatal("streamLayeredImage output was not classified as an image")
	}
	if publishableImagePath(archive) {
		t.Fatal("arbitrary regular file was classified as an image")
	}
	if publishableImagePath(dir) {
		t.Fatal("directory output was classified as an image")
	}
}

func TestContainerImageRepository(t *testing.T) {
	for _, test := range []struct {
		name       string
		repository string
		tag        string
		want       string
	}{
		{name: "unscoped", repository: "Owner/Repo", tag: "v1.2.3", want: "Owner/Repo"},
		{name: "scoped", repository: "Owner/Repo", tag: "packages/api/v1.2.3", want: "Owner/Repo/packages/api"},
		{name: "nested", repository: "Owner/Repo", tag: "packages/api/client/v1.2.3", want: "Owner/Repo/packages/api/client"},
		{name: "mixed case", repository: "Owner/Repo", tag: "Packages/API/v1.2.3", want: "Owner/Repo/Packages/API"},
		{name: "empty repository", repository: "", tag: "packages/api/v1.2.3", want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := containerImageRepository(test.repository, parseReleaseTag(test.tag))
			if got != test.want {
				t.Fatalf("containerImageRepository() = %q; want %q", got, test.want)
			}
		})
	}
}

func TestValidateImagePackageDestination(t *testing.T) {
	image := releasePackagePlan{
		pkg:       "packages.image",
		imageName: "owner/app",
		imageTag:  "1.2.3",
		image:     true,
	}
	mismatchedImage := image
	mismatchedImage.imageTag = "latest"
	for _, test := range []struct {
		name       string
		cfg        config
		repository string
		pkg        releasePackagePlan
		wantErr    bool
	}{
		{name: "unscoped", cfg: config{containerRegistry: "ghcr.io"}, repository: "Owner/Repo", pkg: image},
		{name: "scoped", cfg: config{containerRegistry: "ghcr.io"}, repository: "Owner/Repo/packages/api", pkg: image},
		{name: "mixed case scope", cfg: config{containerRegistry: "ghcr.io"}, repository: "Owner/Repo/Packages/API", pkg: image},
		{name: "invalid scope", cfg: config{containerRegistry: "ghcr.io"}, repository: "owner/repo/packages/@api", pkg: image, wantErr: true},
		{name: "missing registry", cfg: config{}, repository: "owner/repo/packages/api", pkg: image, wantErr: true},
		{name: "missing repository", cfg: config{containerRegistry: "ghcr.io"}, repository: "", pkg: image, wantErr: true},
		{name: "dry run still validates", cfg: config{containerRegistry: "ghcr.io", dryRun: true}, repository: "owner/repo/packages/@api", pkg: image, wantErr: true},
		{name: "mismatched image tag", cfg: config{}, repository: "", pkg: mismatchedImage},
		{name: "archive only", cfg: config{}, repository: "", pkg: releasePackagePlan{pkg: "packages.archive"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateImagePackageDestination(test.cfg, test.repository, parseReleaseTag("v1.2.3"), test.pkg)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateImagePackageDestination() error = %v; wantErr %v", err, test.wantErr)
			}
		})
	}

	if err := validateImageDestination(config{containerRegistry: "ghcr.io"}, "owner/repo/packages/api", "1.2.3/bad"); err == nil {
		t.Fatal("invalid container image tag was accepted")
	}
}

func TestPackageMainProgramPathPrefersBinOutput(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "out")
	bin := filepath.Join(root, "bin")
	for _, path := range []string{filepath.Join(out, "bin", "app"), filepath.Join(bin, "bin", "app")} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("app"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	got := packageMainProgramPath([]packageOutput{{Name: "out", Path: out}, {Name: "bin", Path: bin}}, "app")
	want := filepath.Join(bin, "bin", "app")
	if got != want {
		t.Fatalf("packageMainProgramPath() = %q; want %q", got, want)
	}
}

func TestShouldBundleAppImage(t *testing.T) {
	script := filepath.Join(t.TempDir(), "script")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	native, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name string
		cfg  config
		pkg  releasePackagePlan
		path string
		want bool
	}{
		{
			name: "disabled script",
			pkg:  releasePackagePlan{mainProgram: "app", platform: platform{OS: "linux"}},
			path: script,
		},
		{
			name: "enabled script",
			cfg:  config{bundleAppImage: true},
			pkg:  releasePackagePlan{mainProgram: "app", platform: platform{OS: "linux"}},
			path: script,
			want: true,
		},
		{
			name: "native binary",
			cfg:  config{bundleAppImage: true},
			pkg:  releasePackagePlan{mainProgram: "app", platform: platform{OS: "linux"}},
			path: native,
		},
		{
			name: "non-linux script",
			cfg:  config{bundleAppImage: true},
			pkg:  releasePackagePlan{mainProgram: "app", platform: platform{OS: "darwin"}},
			path: script,
		},
		{
			name: "missing main program",
			cfg:  config{bundleAppImage: true},
			pkg:  releasePackagePlan{platform: platform{OS: "linux"}},
			path: script,
		},
		{
			name: "missing path",
			cfg:  config{bundleAppImage: true},
			pkg:  releasePackagePlan{mainProgram: "app", platform: platform{OS: "linux"}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldBundleAppImage(test.cfg, test.pkg, test.path); got != test.want {
				t.Fatalf("shouldBundleAppImage() = %t; want %t", got, test.want)
			}
		})
	}
}

func TestIsNativeBinary(t *testing.T) {
	native, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !isNativeBinary(native) {
		t.Fatalf("isNativeBinary(%q) = false; want true", native)
	}

	script := filepath.Join(t.TempDir(), "script")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if isNativeBinary(script) {
		t.Fatalf("isNativeBinary(%q) = true; want false", script)
	}
}

func testPreparedRelease(tag string, kind packageKind, name string, dependencies ...string) preparedRelease {
	return preparedRelease{
		releaseGroup: releaseGroup{tag: parseReleaseTag(tag)},
		publications: &packagePublicationSet{packages: []packagePublication{{
			kind:         kind,
			name:         name,
			manifestName: name,
			dependencies: dependencies,
		}}},
	}
}

func TestPublishReleasesOrdersDependenciesFirst(t *testing.T) {
	prepared := []preparedRelease{
		testPreparedRelease("b/v1.0.0", packageCargo, "b", "a", "serde"),
		testPreparedRelease("c/v1.0.0", packageNPM, "c"),
		testPreparedRelease("a/v1.0.0", packageCargo, "a"),
		// A package of another kind with the same name is not a dependency.
		testPreparedRelease("d/v1.0.0", packageNPM, "d", "b"),
	}
	var published []string
	err := publishReleases(config{}, prepared, func(ready preparedRelease, unpublished func(packagePublication) []string) error {
		if unpublished != nil {
			t.Fatal("unpublished dependencies reported outside a dry run")
		}
		published = append(published, ready.tag.full)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(published, ","), "c/v1.0.0,a/v1.0.0,b/v1.0.0,d/v1.0.0"; got != want {
		t.Fatalf("published = %s; want %s", got, want)
	}
}

func TestPublishReleasesSkipsDependentsOfFailedRelease(t *testing.T) {
	prepared := []preparedRelease{
		testPreparedRelease("a/v1.0.0", packageCargo, "a"),
		testPreparedRelease("b/v1.0.0", packageCargo, "b", "a"),
		testPreparedRelease("c/v1.0.0", packageCargo, "c"),
		testPreparedRelease("d/v1.0.0", packageCargo, "d", "b"),
	}
	var published []string
	err := publishReleases(config{}, prepared, func(ready preparedRelease, _ func(packagePublication) []string) error {
		if ready.tag.full == "a/v1.0.0" {
			return errors.New("registry unavailable")
		}
		published = append(published, ready.tag.full)
		return nil
	})
	if got, want := strings.Join(published, ","), "c/v1.0.0"; got != want {
		t.Fatalf("published = %s; want %s", got, want)
	}
	for _, want := range []string{
		"a/v1.0.0: registry unavailable",
		"b/v1.0.0: skipped because a/v1.0.0 failed",
		"d/v1.0.0: skipped because b/v1.0.0 failed",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("publishReleases() error = %v; want %q", err, want)
		}
	}
}

// A release that can't be prepared fails the run and skips its dependents, even those that
// a dependency cycle places first, while unrelated releases are still published.
func TestPublishReleasesContinuesAfterPreparationFailures(t *testing.T) {
	output := captureHumanOutput(t)
	broken := testPreparedRelease("broken/v1.0.0", packageNPM, "broken")
	broken.err = errors.New("package.json is invalid")
	prepared := []preparedRelease{
		{releaseGroup: releaseGroup{packages: []releasePackagePlan{{pkg: "packages.unevaluable"}}, err: errors.New("evaluating packages.unevaluable: failed")}},
		testPreparedRelease("a/v1.0.0", packageNPM, "a", "b"),
		testPreparedRelease("b/v1.0.0", packageNPM, "b", "a", "c"),
		testPreparedRelease("c/v1.0.0", packageNPM, "c", "broken"),
		broken,
		testPreparedRelease("ok/v1.0.0", packageNPM, "ok"),
	}
	var published []string
	err := publishReleases(config{}, prepared, func(ready preparedRelease, _ func(packagePublication) []string) error {
		published = append(published, ready.tag.full)
		return nil
	})
	if got, want := strings.Join(published, ","), "ok/v1.0.0"; got != want {
		t.Fatalf("published = %s; want %s", got, want)
	}
	if err == nil {
		t.Fatal("publishReleases() returned nil error after preparation failures")
	}
	lines := strings.Split(err.Error(), "\n")
	for _, want := range []string{
		"evaluating packages.unevaluable: failed",
		"broken/v1.0.0: package.json is invalid",
		"c/v1.0.0: skipped because broken/v1.0.0 failed",
		"a/v1.0.0: skipped because b/v1.0.0 failed",
	} {
		if !slices.Contains(lines, want) {
			t.Fatalf("publishReleases() error = %v; want line %q", err, want)
		}
	}
	for _, want := range []string{"  packages.unevaluable\n    warning: failed\n", "  broken/v1.0.0\n    warning: failed\n", "  ok/v1.0.0\n    released\n"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("output = %s; want %q in the summary", output, want)
		}
	}
}

func TestPrepareReleasesContinuesAfterFailures(t *testing.T) {
	captureHumanOutput(t)
	untagged := releaseGroup{packages: []releasePackagePlan{{pkg: "packages.untagged"}}, err: errors.New("ambiguous tag")}
	groups := []releaseGroup{untagged}
	for _, tag := range []string{"a/v2.0.0", "b/v1.0.0", "c/v1.0.0", "d/v1.0.0"} {
		groups = append(groups, releaseGroup{tag: parseReleaseTag(tag)})
	}
	gleam, _ := testGleamPathDependencyRelease(t)
	unreleased, _ := testGleamPathDependencyRelease(t)
	unreleased.publications.packages[0].pathDependencies = map[string]string{"missing": "../missing"}
	prepared := prepareReleases(groups, func(group releaseGroup) (preparedRelease, error) {
		ready := preparedRelease{releaseGroup: group}
		switch group.tag.full {
		case "a/v2.0.0":
			return ready, errors.New("invalid manifest")
		case "b/v1.0.0":
			ready.publications = gleam.publications
		case "c/v1.0.0":
			ready.publications = unreleased.publications
		case "d/v1.0.0":
		default:
			t.Fatalf("prepared %s, which already failed", group.name())
		}
		return ready, nil
	}, func(group releaseGroup) *packagePublicationSet {
		if group.tag.full != "a/v2.0.0" {
			return nil
		}
		return &packagePublicationSet{packages: []packagePublication{{kind: packageGleam, registry: registryHexPM, manifestName: "a", version: "2.0.0"}}}
	}, releasedTags())

	want := map[string]string{"packages.untagged": "ambiguous tag", "a/v2.0.0": "invalid manifest", "b/v1.0.0": "", "c/v1.0.0": "missing", "d/v1.0.0": ""}
	if len(prepared) != len(want) {
		t.Fatalf("prepareReleases() returned %d releases; want %d", len(prepared), len(want))
	}
	for _, ready := range prepared {
		message := want[ready.name()]
		if (ready.err == nil) != (message == "") || (ready.err != nil && !strings.Contains(ready.err.Error(), message)) {
			t.Errorf("%s error = %v; want %q", ready.name(), ready.err, message)
		}
	}
	// b depends on a, which it finds in the run although a failed.
	if got := unpreparedReleases(prepared, releaseDependencies(prepared)); !slices.Equal(got, []bool{true, true, true, true, false}) {
		t.Fatalf("unpreparedReleases() = %t; want only d prepared", got)
	}
}

// Two packages that share a source, of which one fails, publish the same package.
func TestPrepareReleasesKeepsDependentsOfPublishedPackage(t *testing.T) {
	captureHumanOutput(t)
	groups := []releaseGroup{
		{packages: []releasePackagePlan{{pkg: "packages.lib-static"}}, err: errors.New("invalid meta.releaseNamespace")},
		{tag: parseReleaseTag("lib/v1.0.0")},
		{tag: parseReleaseTag("app/v1.0.0")},
		{tag: parseReleaseTag("other/v1.0.0")},
	}
	prepared := prepareReleases(groups, func(group releaseGroup) (preparedRelease, error) {
		switch group.tag.full {
		case "lib/v1.0.0":
			return testPreparedRelease(group.tag.full, packageNPM, "lib"), nil
		case "app/v1.0.0":
			return testPreparedRelease(group.tag.full, packageNPM, "app", "lib"), nil
		default:
			return testPreparedRelease(group.tag.full, packageNPM, "other", "static-only"), nil
		}
	}, func(releaseGroup) *packagePublicationSet {
		return &packagePublicationSet{packages: []packagePublication{{kind: packageNPM, manifestName: "lib"}, {kind: packageNPM, manifestName: "static-only"}}}
	}, noReleasedTags(t))

	if got := unpreparedReleases(prepared, releaseDependencies(prepared)); !slices.Equal(got, []bool{true, false, false, true}) {
		t.Fatalf("unpreparedReleases() = %t; want lib-static and its only dependent", got)
	}
}

func TestPrepareReleasesSkipsPathDependentsOfPackageWithoutVersion(t *testing.T) {
	captureHumanOutput(t)
	gleam, dir := testGleamPathDependencyRelease(t)
	groups := []releaseGroup{{packages: []releasePackagePlan{{pkg: "packages.a"}}, err: errors.New("evaluating packages.a: failed")}, gleam.releaseGroup}
	prepared := prepareReleases(groups, func(releaseGroup) (preparedRelease, error) {
		return gleam, nil
	}, func(releaseGroup) *packagePublicationSet {
		return &packagePublicationSet{packages: []packagePublication{{kind: packageGleam, registry: registryHexPM, manifestName: "a"}}}
	}, noReleasedTags(t))

	if err := prepared[1].err; err != nil {
		t.Fatalf("release of b failed with %v; want it skipped", err)
	}
	err := publishReleases(config{}, prepared, func(ready preparedRelease, _ func(packagePublication) []string) error {
		t.Fatalf("published %s", ready.name())
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "b/v1.0.0: skipped because packages.a failed") {
		t.Fatalf("publishReleases() error = %v; want b skipped", err)
	}
	if got, ok := gleamDependency(t, filepath.Join(dir, "gleam.toml"), "a").(map[string]any); !ok || got["path"] != "../a" {
		t.Fatalf("dependency a = %v; want its path", got)
	}
}

func TestPathDependencyVersionPrefersPreparedRelease(t *testing.T) {
	gleam, _ := testGleamPathDependencyRelease(t)
	failed := testRebar3Release("a/v2.0.0", "a")
	failed.err = errors.New("failed")
	prepared := []preparedRelease{failed, gleam, testRebar3Release("a/v1.2.0", "a")}
	version, err := pathDependencyVersion(gleam.publications.packages[0], "a", prepared, 1, noReleasedTags(t))
	if err != nil || version != "1.2.0" {
		t.Fatalf("pathDependencyVersion() = %q, %v; want 1.2.0", version, err)
	}
}

func TestSafeRetention(t *testing.T) {
	output := captureHumanOutput(t)
	ready := testPreparedRelease("v1.0.0", packageNPM, "app")
	failed := testPreparedRelease("lib/v1.0.0", packageNPM, "lib")
	failed.err = errors.New("invalid manifest")
	unresolved := preparedRelease{releaseGroup: releaseGroup{packages: []releasePackagePlan{{pkg: "packages.ambiguous"}}, err: errors.New("ambiguous tag")}}

	// A release that failed with a known tag is missing as a whole, and isn't cleaned up for.
	if got := safeRetention(2, []preparedRelease{ready, failed}); got != 2 {
		t.Fatalf("safeRetention() = %d; want 2", got)
	}
	if got := safeRetention(0, []preparedRelease{ready, unresolved}); got != 0 || output.Len() != 0 {
		t.Fatalf("safeRetention() = %d with output %q; want 0 and no warning when cleanup is off", got, output)
	}
	if got := safeRetention(1, []preparedRelease{ready, unresolved}); got != 0 || !strings.Contains(output.String(), "packages.ambiguous") {
		t.Fatalf("safeRetention() = %d with output %q; want 0 and a warning about packages.ambiguous", got, output)
	}
}

func TestPreparationErrorsOfOneRelease(t *testing.T) {
	failure := errors.New("invalid manifest")
	ready := preparedRelease{releaseGroup: releaseGroup{tag: parseReleaseTag("v1.0.0"), err: failure}}
	if err := preparationErrors([]preparedRelease{ready}); err == nil || err.Error() != "invalid manifest" {
		t.Fatalf("preparationErrors() = %v; want %v", err, failure)
	}
	ready.err = nil
	if err := preparationErrors([]preparedRelease{ready}); err != nil {
		t.Fatalf("preparationErrors() = %v; want nil", err)
	}
}

func TestPublishReleasesKeepsOrderOfDependencyCycle(t *testing.T) {
	prepared := []preparedRelease{
		testPreparedRelease("a/v1.0.0", packageNPM, "a", "b"),
		testPreparedRelease("b/v1.0.0", packageNPM, "b", "a"),
	}
	var published []string
	err := publishReleases(config{}, prepared, func(ready preparedRelease, _ func(packagePublication) []string) error {
		published = append(published, ready.tag.full)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(published, ","), "a/v1.0.0,b/v1.0.0"; got != want {
		t.Fatalf("published = %s; want %s", got, want)
	}
}

func TestPublishReleasesReportsUnpublishedDependenciesInDryRun(t *testing.T) {
	prepared := []preparedRelease{
		testPreparedRelease("a/v1.0.0", packageCargo, "a"),
		testPreparedRelease("b/v1.0.0", packageCargo, "b", "a", "serde"),
	}
	pending := map[string][]string{}
	err := publishReleases(config{dryRun: true}, prepared, func(ready preparedRelease, unpublished func(packagePublication) []string) error {
		pending[ready.tag.full] = unpublished(ready.publicationList()[0])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending["a/v1.0.0"]) != 0 || !slices.Equal(pending["b/v1.0.0"], []string{"a"}) {
		t.Fatalf("unpublished dependencies = %v; want only a for b", pending)
	}
}
