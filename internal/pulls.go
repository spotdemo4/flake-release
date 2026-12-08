package flakerelease

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// pullRequestReferenceRE matches a "#123" reference that is not qualified with a
// repository, such as "owner/repo#123", or already part of a word, an HTML entity, or a
// Markdown link.
var pullRequestReferenceRE = regexp.MustCompile("(^|[^\\w/#&\\[`-])#([0-9]+)\\b")

// githubDotComAPI is the API of a github.com upstream repository. Tests replace it.
var githubDotComAPI = "https://api.github.com"

// errNotRepository is returned for a candidate upstream URL, such as a homepage, that
// is not a repository on a GitHub, Gitea, or Forgejo host.
var errNotRepository = errors.New("not a repository on a GitHub, Gitea, or Forgejo host")

// pullRequestForge is a repository on a git host whose pull requests a changelog may link.
type pullRequestForge struct {
	github bool
	// server is the host's web URL, without a trailing slash.
	server string
	api    string
	repo   repository
	token  string
}

func (forge *pullRequestForge) name() string {
	return forge.repo.owner + "/" + forge.repo.name
}

func (forge *pullRequestForge) webURL() string {
	return forge.server + "/" + forge.repo.path()
}

func (forge *pullRequestForge) pullRequestURL(number string) string {
	if forge.github {
		return forge.webURL() + "/pull/" + number
	}
	return forge.webURL() + "/pulls/" + number
}

// get looks up path under the repository's API endpoint. A missing resource is not found.
func (forge *pullRequestForge) get(path string) ([]byte, bool, error) {
	lookup := registryLookup{url: forge.api + "/repos/" + forge.repo.path() + path, accept: jsonAccept}
	if forge.github {
		lookup.accept = githubAccept
	}
	if forge.token != "" {
		scheme := tokenAuthScheme
		if forge.github {
			scheme = githubAuthScheme
		}
		lookup.authorization = scheme + " " + forge.token
		lookup.secrets = []string{forge.token}
	}
	return lookup.find()
}

// mergedAs reports whether the repository's pull request number was merged as commit.
func (forge *pullRequestForge) mergedAs(number string, commit string) (bool, error) {
	body, found, err := forge.get("/pulls/" + number)
	if err != nil || !found {
		return false, err
	}
	var pull struct {
		Merged         bool   `json:"merged"`
		MergeCommitSHA string `json:"merge_commit_sha"`
	}
	if err := json.Unmarshal(body, &pull); err != nil {
		return false, fmt.Errorf("parsing pull request %s#%s: %w", forge.name(), number, err)
	}
	return pull.Merged && strings.EqualFold(pull.MergeCommitSHA, commit), nil
}

// pullRequestLinker links "#123" references in changelog subjects to the pull requests
// of the repository the release repository mirrors or was forked from, since the release
// host would otherwise link them to its own unrelated issues and pull requests.
type pullRequestLinker struct {
	release     *pullRequestForge
	upstreamURL string
	githubToken string
	upstreams   []*pullRequestForge
	discovered  bool
	// failedHosts holds the API endpoints of hosts that failed a lookup, so a host that
	// is down or rate limits requests is warned about once and not asked again.
	failedHosts map[string]bool
}

// newPullRequestLinker returns a linker for the release repository, or nil when the
// repository is unknown. upstreamURL, when set, replaces the detected upstream repositories.
func newPullRequestLinker(cfg config, provider releaseProvider) *pullRequestLinker {
	repo, err := parseRepository(cfg.gitRepository)
	if err != nil {
		return nil
	}
	release := &pullRequestForge{repo: repo, token: cfg.gitToken}
	switch provider {
	case releaseGitHub:
		release.github = true
		release.server = strings.TrimRight(firstNonEmpty(cfg.gitServerURL, "https://github.com"), "/")
		release.api = githubAPIBase(cfg)
	case releaseGitea, releaseForgejo:
		if cfg.gitServerURL == "" {
			return nil
		}
		release.server = strings.TrimRight(cfg.gitServerURL, "/")
		release.api = giteaAPIBase(cfg)
	default:
		return nil
	}
	return &pullRequestLinker{
		release:     release,
		upstreamURL: cfg.gitUpstreamURL,
		githubToken: os.Getenv("GITHUB_TOKEN"),
		failedHosts: map[string]bool{},
	}
}

// linkSubject rewrites the "#123" references in a commit subject that are pull requests
// merged as commit in an upstream repository into links to them. Other references are
// kept, since they may be the release repository's own issues and pull requests.
func (linker *pullRequestLinker) linkSubject(subject string, commit string) string {
	if linker == nil || !pullRequestReferenceRE.MatchString(subject) {
		return subject
	}
	return pullRequestReferenceRE.ReplaceAllStringFunc(subject, func(match string) string {
		groups := pullRequestReferenceRE.FindStringSubmatch(match)
		prefix, number := groups[1], groups[2]
		for _, forge := range linker.upstreamForges() {
			if linker.hostFailed(forge) {
				continue
			}
			merged, err := forge.mergedAs(number, commit)
			if err != nil {
				linker.lookupFailed(forge, err)
				continue
			}
			if merged {
				return prefix + "[" + forge.name() + "#" + number + "](" + forge.pullRequestURL(number) + ")"
			}
		}
		return match
	})
}

func (linker *pullRequestLinker) hostFailed(forge *pullRequestForge) bool {
	return linker.failedHosts[strings.ToLower(forge.api)]
}

// lookupFailed warns that forge's host failed a lookup and stops asking it.
func (linker *pullRequestLinker) lookupFailed(forge *pullRequestForge, err error) {
	linker.failedHosts[strings.ToLower(forge.api)] = true
	warn("not linking pull requests to repositories on %s: %v", forge.server, err)
}

// upstreamForges returns the repositories that references may belong to: GIT_UPSTREAM_URL,
// or the release repository's fork parent, the repository it pull mirrors, and its
// homepage, when they are repositories on a GitHub, Gitea, or Forgejo host.
func (linker *pullRequestLinker) upstreamForges() []*pullRequestForge {
	if linker.discovered {
		return linker.upstreams
	}
	linker.discovered = true

	if linker.upstreamURL != "" {
		forge, err := linker.forgeFromURL(linker.upstreamURL)
		if err != nil {
			warn("not linking pull requests to GIT_UPSTREAM_URL: %v", err)
			return nil
		}
		if forge != nil {
			linker.upstreams = []*pullRequestForge{forge}
		}
		return linker.upstreams
	}

	body, found, err := linker.release.get("")
	if err != nil || !found {
		if err == nil {
			err = fmt.Errorf("repository %s not found", linker.release.name())
		}
		warn("not linking pull requests to an upstream repository: %v", err)
		return nil
	}
	var metadata struct {
		Parent *struct {
			HTMLURL string `json:"html_url"`
		} `json:"parent"`
		Mirror      bool   `json:"mirror"`
		OriginalURL string `json:"original_url"`
		Homepage    string `json:"homepage"`
		Website     string `json:"website"`
	}
	if err := json.Unmarshal(body, &metadata); err != nil {
		warn("not linking pull requests to an upstream repository: parsing repository %s: %v", linker.release.name(), err)
		return nil
	}
	var candidates []string
	if metadata.Parent != nil {
		candidates = append(candidates, metadata.Parent.HTMLURL)
	}
	if metadata.Mirror {
		candidates = append(candidates, metadata.OriginalURL)
	}
	candidates = append(candidates, metadata.Homepage, metadata.Website)

	seen := map[string]bool{strings.ToLower(linker.release.webURL()): true}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		forge, err := linker.forgeFromURL(candidate)
		if err != nil {
			// A homepage is often a website rather than a repository.
			detail("not linking pull requests to %s: %v", candidate, err)
			continue
		}
		if forge == nil || seen[strings.ToLower(forge.webURL())] {
			continue
		}
		seen[strings.ToLower(forge.webURL())] = true
		linker.upstreams = append(linker.upstreams, forge)
	}
	for _, forge := range linker.upstreams {
		info("linking pull request references to %s", forge.webURL())
	}
	return linker.upstreams
}

// forgeFromURL returns the repository at a web URL such as https://host/owner/repo,
// checking that its host serves the repository through a GitHub, Gitea, or Forgejo API.
// It returns an error wrapping errNotRepository when it does not. A host that fails the
// lookup, such as by rate limiting it, is warned about, and forgeFromURL returns nil for
// it, as it does for the release repository.
func (linker *pullRequestLinker) forgeFromURL(raw string) (*pullRequestForge, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("%q is not an http or https URL: %w", raw, errNotRepository)
	}
	segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(segments) < 2 || segments[0] == "" {
		return nil, fmt.Errorf("%q: %w", raw, errNotRepository)
	}
	owner := segments[len(segments)-2]
	name := strings.TrimSuffix(segments[len(segments)-1], ".git")
	if owner == "" || name == "" {
		return nil, fmt.Errorf("%q: %w", raw, errNotRepository)
	}
	base := parsed.Scheme + "://" + parsed.Host
	if prefix := strings.Join(segments[:len(segments)-2], "/"); prefix != "" {
		base += "/" + prefix
	}

	forge := &pullRequestForge{server: base, repo: repository{owner: owner, name: name}}
	release := linker.release
	switch {
	case strings.EqualFold(base, release.server):
		if strings.EqualFold(forge.webURL(), release.webURL()) {
			return nil, nil
		}
		// The release token is only sent to the release host.
		forge.github = release.github
		forge.api = release.api
		forge.token = release.token
	case strings.EqualFold(parsed.Host, "github.com") || strings.EqualFold(parsed.Host, "www.github.com"):
		forge.github = true
		forge.server = "https://github.com"
		forge.api = githubDotComAPI
		forge.token = linker.githubToken
	default:
		forge.api = base + "/api/v1"
	}

	if linker.hostFailed(forge) {
		return nil, nil
	}
	body, found, err := forge.get("")
	if err != nil {
		linker.lookupFailed(forge, err)
		return nil, nil
	}
	// A website may answer any path, so the response must describe a repository.
	var metadata struct {
		FullName string `json:"full_name"`
	}
	if !found || json.Unmarshal(body, &metadata) != nil || metadata.FullName == "" {
		return nil, fmt.Errorf("%s: %w", forge.webURL(), errNotRepository)
	}
	return forge, nil
}
