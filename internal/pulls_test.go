package flakerelease

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	git "github.com/go-git/go-git/v6"
)

const (
	pullTestCommit = "440a7a4be6f2c586ca683473e26b3266d895a5b7"
	pullTestOther  = "15593e67d4193d54b31bb48b288757067b016646"
)

// pullTestForge serves a repository and its pull requests through a GitHub or Gitea API.
type pullTestForge struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []string
	auth     []string
}

type pullTestRepo struct {
	metadata map[string]any
	// pulls maps a pull request number to the commit it was merged as, or "" when open.
	pulls map[string]string
	// fail answers pull request lookups with a rate limit error.
	fail bool
	// failMetadata answers repository lookups with a server error.
	failMetadata bool
}

func newPullTestForge(t *testing.T, apiPrefix string, repos map[string]pullTestRepo) *pullTestForge {
	t.Helper()
	forge := &pullTestForge{}
	forge.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forge.mu.Lock()
		forge.requests = append(forge.requests, r.URL.Path)
		forge.auth = append(forge.auth, r.Header.Get("Authorization"))
		forge.mu.Unlock()

		path, ok := strings.CutPrefix(r.URL.Path, apiPrefix+"/repos/")
		if !ok {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>website</html>"))
			return
		}
		parts := strings.Split(path, "/")
		if len(parts) < 2 {
			http.NotFound(w, r)
			return
		}
		repo, ok := repos[parts[0]+"/"+parts[1]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		switch {
		case len(parts) == 2 && repo.failMetadata:
			http.Error(w, `{"message":"unavailable"}`, http.StatusServiceUnavailable)
		case len(parts) == 2:
			metadata := map[string]any{"full_name": parts[0] + "/" + parts[1]}
			maps.Copy(metadata, repo.metadata)
			data, _ := json.Marshal(metadata)
			// {server} stands for this server's URL, which is unknown until it starts.
			_, _ = w.Write([]byte(strings.ReplaceAll(string(data), "{server}", "http://"+r.Host)))
		case len(parts) == 4 && parts[2] == "pulls":
			if repo.fail {
				http.Error(w, `{"message":"rate limited"}`, http.StatusForbidden)
				return
			}
			commit, ok := repo.pulls[parts[3]]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"merged": commit != "", "merge_commit_sha": commit})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(forge.server.Close)
	return forge
}

func (forge *pullTestForge) requestCount(prefix string) int {
	forge.mu.Lock()
	defer forge.mu.Unlock()
	count := 0
	for _, request := range forge.requests {
		if strings.HasPrefix(request, prefix) {
			count++
		}
	}
	return count
}

func TestPullRequestReferenceRE(t *testing.T) {
	tests := []struct {
		subject string
		want    []string
	}{
		{subject: "feat: thing (#101)", want: []string{"101"}},
		{subject: "#7 at start", want: []string{"7"}},
		{subject: "fix: one #2, two #3", want: []string{"2", "3"}},
		{subject: "chore: owner/repo#12", want: nil},
		{subject: "chore: word#12", want: nil},
		{subject: "chore: [#12](https://example.com)", want: nil},
		{subject: "chore: &#12; entity", want: nil},
		{subject: "chore: ##12", want: nil},
		{subject: "chore: #12a", want: nil},
		{subject: "chore: `#12`", want: nil},
	}
	for _, test := range tests {
		var got []string
		for _, match := range pullRequestReferenceRE.FindAllStringSubmatch(test.subject, -1) {
			got = append(got, match[2])
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("references in %q = %q; want %q", test.subject, got, test.want)
		}
	}
}

func TestNilPullRequestLinker(t *testing.T) {
	var linker *pullRequestLinker
	if got := linker.linkSubject("feat: thing (#1)", pullTestCommit); got != "feat: thing (#1)" {
		t.Fatalf("linkSubject() = %q", got)
	}
	if linker := newPullRequestLinker(config{gitRepository: "invalid"}, releaseGitHub); linker != nil {
		t.Fatalf("newPullRequestLinker(invalid repository) = %#v; want nil", linker)
	}
	if linker := newPullRequestLinker(config{gitRepository: "owner/repo"}, releaseForgejo); linker != nil {
		t.Fatalf("newPullRequestLinker(no Forgejo server) = %#v; want nil", linker)
	}
}

func TestPullRequestLinkerLinksMirrorHomepage(t *testing.T) {
	upstream := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"llc/nix-init": {pulls: map[string]string{
			"101": pullTestCommit,
			"102": pullTestOther,
			"104": "",
		}},
	})
	// GitHub Enterprise, so that the release host is a test server.
	release := newPullTestForge(t, "/api/v3", map[string]pullTestRepo{
		"spotdemo4/nix-init": {
			metadata: map[string]any{"homepage": upstream.server.URL + "/llc/nix-init"},
			pulls:    map[string]string{"101": pullTestOther},
		},
	})
	linker := newPullRequestLinker(config{
		gitRepository: "spotdemo4/nix-init",
		gitServerURL:  release.server.URL,
		gitToken:      "release-token",
	}, releaseGitHub)

	tests := map[string]string{
		"feat: enable things (#101)":       "feat: enable things ([llc/nix-init#101](" + upstream.server.URL + "/llc/nix-init/pulls/101))",
		"chore: merged as another (#102)":  "chore: merged as another (#102)",
		"chore: not a pull request (#103)": "chore: not a pull request (#103)",
		"chore: still open (#104)":         "chore: still open (#104)",
		"chore: no references":             "chore: no references",
	}
	for subject, want := range tests {
		if got := linker.linkSubject(subject, pullTestCommit); got != want {
			t.Errorf("linkSubject(%q) = %q; want %q", subject, got, want)
		}
	}
	if count := release.requestCount("/api/v3/repos/spotdemo4/nix-init"); count != 1 {
		t.Errorf("release repository requests = %d; want 1 metadata lookup", count)
	}
	// The release token is only sent to the release host.
	if slices.ContainsFunc(upstream.auth, func(auth string) bool { return auth != "" }) {
		t.Errorf("upstream requests sent authorization %q", upstream.auth)
	}
}

func TestPullRequestLinkerLinksForkParentOnReleaseHost(t *testing.T) {
	forge := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"fork/repo": {metadata: map[string]any{"parent": map[string]any{"html_url": "{server}/main/repo"}}},
		"main/repo": {pulls: map[string]string{"5": pullTestCommit}},
	})

	linker := newPullRequestLinker(config{
		gitRepository: "fork/repo",
		gitServerURL:  forge.server.URL + "/",
		gitToken:      "release-token",
	}, releaseForgejo)
	want := "fix: crash ([main/repo#5](" + forge.server.URL + "/main/repo/pulls/5))"
	if got := linker.linkSubject("fix: crash (#5)", pullTestCommit); got != want {
		t.Fatalf("linkSubject() = %q; want %q", got, want)
	}
	// The parent is on the release host, so it is sent the release token.
	for i, request := range forge.requests {
		if strings.HasPrefix(request, "/api/v1/repos/main/repo") && forge.auth[i] != "token release-token" {
			t.Errorf("request %s authorization = %q; want the release token", request, forge.auth[i])
		}
	}
}

func TestPullRequestLinkerUpstreamOverride(t *testing.T) {
	upstream := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"llc/repo": {pulls: map[string]string{"9": pullTestCommit}},
	})
	release := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"owner/repo": {metadata: map[string]any{"website": "https://example.invalid/other/repo"}},
	})
	linker := newPullRequestLinker(config{
		gitRepository:  "owner/repo",
		gitServerURL:   release.server.URL,
		gitUpstreamURL: upstream.server.URL + "/llc/repo.git",
	}, releaseGitea)
	want := "feat: x ([llc/repo#9](" + upstream.server.URL + "/llc/repo/pulls/9))"
	if got := linker.linkSubject("feat: x (#9)", pullTestCommit); got != want {
		t.Fatalf("linkSubject() = %q; want %q", got, want)
	}
	if count := release.requestCount("/"); count != 0 {
		t.Fatalf("release host requests = %d; want none with GIT_UPSTREAM_URL", count)
	}
}

func TestPullRequestLinkerSkipsWebsitesAndReleaseRepository(t *testing.T) {
	release := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"owner/repo": {metadata: map[string]any{
			// The pull mirror source is the release repository itself.
			"mirror":       true,
			"original_url": "{server}/owner/repo",
			"website":      "https://docs.example.invalid",
		}},
	})
	linker := newPullRequestLinker(config{gitRepository: "owner/repo", gitServerURL: release.server.URL}, releaseForgejo)
	if got := linker.linkSubject("feat: x (#1)", pullTestCommit); got != "feat: x (#1)" {
		t.Fatalf("linkSubject() = %q; want it unchanged", got)
	}
	if upstreams := linker.upstreamForges(); len(upstreams) != 0 {
		t.Fatalf("upstreams = %d; want none", len(upstreams))
	}

	website := newPullTestForge(t, "/api/v1", nil)
	linker = newPullRequestLinker(config{gitRepository: "owner/repo", gitServerURL: release.server.URL}, releaseForgejo)
	if _, err := linker.forgeFromURL(website.server.URL + "/blog/post"); err == nil {
		t.Fatal("forgeFromURL(website) succeeded; want an error")
	}
}

func TestPullRequestLinkerStopsAfterLookupFailure(t *testing.T) {
	upstream := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"llc/repo": {fail: true},
	})
	release := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"owner/repo": {metadata: map[string]any{"website": upstream.server.URL + "/llc/repo"}},
	})
	linker := newPullRequestLinker(config{gitRepository: "owner/repo", gitServerURL: release.server.URL}, releaseForgejo)
	for _, subject := range []string{"feat: a (#1)", "feat: b (#2)"} {
		if got := linker.linkSubject(subject, pullTestCommit); got != subject {
			t.Fatalf("linkSubject(%q) = %q; want it unchanged", subject, got)
		}
	}
	if count := upstream.requestCount("/api/v1/repos/llc/repo/pulls/"); count != 1 {
		t.Fatalf("pull request lookups = %d; want 1 before the host is skipped", count)
	}
}

func TestPullRequestLinkerLinksGitHubUpstream(t *testing.T) {
	upstream := newPullTestForge(t, "", map[string]pullTestRepo{
		"up/repo": {pulls: map[string]string{"3": pullTestCommit}},
	})
	original := githubDotComAPI
	githubDotComAPI = upstream.server.URL
	t.Cleanup(func() { githubDotComAPI = original })
	t.Setenv("GITHUB_TOKEN", "github-token")

	release := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"owner/repo": {metadata: map[string]any{"website": "https://www.github.com/up/repo/"}},
	})
	linker := newPullRequestLinker(config{
		gitRepository: "owner/repo",
		gitServerURL:  release.server.URL,
		gitToken:      "release-token",
	}, releaseForgejo)
	want := "feat: x ([up/repo#3](https://github.com/up/repo/pull/3))"
	if got := linker.linkSubject("feat: x (#3)", pullTestCommit); got != want {
		t.Fatalf("linkSubject() = %q; want %q", got, want)
	}
	for i, request := range upstream.requests {
		if upstream.auth[i] != "Bearer github-token" {
			t.Errorf("github.com request %s authorization = %q; want GITHUB_TOKEN", request, upstream.auth[i])
		}
	}
}

func TestPullRequestLinkerLinksGitHubForkParentOnReleaseHost(t *testing.T) {
	// GitHub Enterprise, so that the release host is a test server.
	forge := newPullTestForge(t, "/api/v3", map[string]pullTestRepo{
		"fork/repo": {metadata: map[string]any{"parent": map[string]any{"html_url": "{server}/main/repo"}}},
		"main/repo": {pulls: map[string]string{"8": pullTestCommit}},
	})
	linker := newPullRequestLinker(config{
		gitRepository: "fork/repo",
		gitServerURL:  forge.server.URL,
		gitToken:      "release-token",
	}, releaseGitHub)
	want := "fix: y ([main/repo#8](" + forge.server.URL + "/main/repo/pull/8))"
	if got := linker.linkSubject("fix: y (#8)", pullTestCommit); got != want {
		t.Fatalf("linkSubject() = %q; want %q", got, want)
	}
	for i, request := range forge.requests {
		if forge.auth[i] != "Bearer release-token" {
			t.Errorf("request %s authorization = %q; want the release token", request, forge.auth[i])
		}
	}
}

func TestPullRequestLinkerStopsAskingFailedHost(t *testing.T) {
	upstream := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"llc/parent": {fail: true},
		"llc/home":   {fail: true},
	})
	release := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"owner/repo": {metadata: map[string]any{
			"parent":  map[string]any{"html_url": upstream.server.URL + "/llc/parent"},
			"website": upstream.server.URL + "/llc/home",
		}},
	})
	linker := newPullRequestLinker(config{gitRepository: "owner/repo", gitServerURL: release.server.URL}, releaseForgejo)
	if got := linker.linkSubject("feat: a (#1)", pullTestCommit); got != "feat: a (#1)" {
		t.Fatalf("linkSubject() = %q; want it unchanged", got)
	}
	// Both repositories are on the host that failed, so only the first one is asked.
	if count := upstream.requestCount("/api/v1/repos/llc/parent/pulls/") + upstream.requestCount("/api/v1/repos/llc/home/pulls/"); count != 1 {
		t.Fatalf("pull request lookups = %d; want 1 before the host is skipped", count)
	}
}

func TestPullRequestLinkerSkipsHostFailingDiscovery(t *testing.T) {
	upstream := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"llc/parent": {failMetadata: true},
		"llc/home":   {pulls: map[string]string{"1": pullTestCommit}},
	})
	release := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"owner/repo": {metadata: map[string]any{
			"parent":  map[string]any{"html_url": upstream.server.URL + "/llc/parent"},
			"website": upstream.server.URL + "/llc/home",
		}},
	})
	linker := newPullRequestLinker(config{gitRepository: "owner/repo", gitServerURL: release.server.URL}, releaseForgejo)
	if upstreams := linker.upstreamForges(); len(upstreams) != 0 {
		t.Fatalf("upstreams = %d; want none after the host failed", len(upstreams))
	}
	if !linker.hostFailed(&pullRequestForge{api: upstream.server.URL + "/api/v1"}) {
		t.Fatal("host that failed a repository lookup is not marked as failed")
	}
	if count := upstream.requestCount("/api/v1/repos/llc/home"); count != 0 {
		t.Fatalf("requests to the failed host's other repository = %d; want none", count)
	}
}

func TestGitChangelogLinksUpstreamPullRequests(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGitRepository(repo)

	root := commitGitTestFile(t, repo, dir, "root")
	createGitTestTag(t, repo, "v1.0.0", root)
	linked := commitGitTestFile(t, repo, dir, "feat: upstream change (#7)\n\nbody mentions #7")
	other := commitGitTestFile(t, repo, dir, "fix: own issue (#8)")
	createGitTestTag(t, repo, "v1.1.0", other)

	upstream := newPullTestForge(t, "/api/v1", map[string]pullTestRepo{
		"llc/repo": {pulls: map[string]string{"7": linked.String(), "8": root.String()}},
	})
	linker := newPullRequestLinker(config{
		gitRepository:  "owner/repo",
		gitServerURL:   "https://example.invalid",
		gitUpstreamURL: upstream.server.URL + "/llc/repo",
	}, releaseForgejo)

	chdir(t, dir)
	path, err := gitChangelog(parseReleaseTag("v1.1.0"), linker)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deletePath(path) })
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "## Features\n\n* feat: upstream change ([llc/repo#7](" + upstream.server.URL + "/llc/repo/pulls/7)) (" + linked.String() + ")\n\n" +
		"## Fixes\n\n* fix: own issue (#8) (" + other.String() + ")\n"
	if string(contents) != want {
		t.Fatalf("changelog = %q; want %q", contents, want)
	}
}
