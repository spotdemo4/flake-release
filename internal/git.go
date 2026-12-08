package flakerelease

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	git "github.com/go-git/go-git/v6"
	gitconfig "github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"golang.org/x/mod/semver"
)

func gitLatestTag() (string, error) {
	repo, err := openGitRepository()
	if err != nil {
		return "", err
	}
	defer closeGitRepository(repo)

	head, err := repo.Head()
	if err != nil {
		return "", err
	}

	taggedCommits, err := tagNamesByCommit(repo)
	if err != nil {
		return "", err
	}

	commits, err := repo.Log(&git.LogOptions{
		From:  head.Hash(),
		Order: git.LogOrderCommitterTime,
	})
	if err != nil {
		return "", err
	}
	defer commits.Close()

	for {
		commit, err := commits.Next()
		if errors.Is(err, storer.ErrStop) {
			break
		}
		if err != nil {
			return "", err
		}

		names := taggedCommits[commit.Hash]
		if len(names) == 0 {
			continue
		}
		if len(names) > 1 {
			sortVersionTags(names)
			return "", fmt.Errorf("latest tagged commit has multiple tags (%s); set TAG explicitly", strings.Join(names, ", "))
		}
		return names[0], nil
	}

	return "", errors.New("no tags found")
}

// gitReachableReleaseTags returns the valid release tags on HEAD or its ancestors,
// sorted by name. Tags that don't point to a commit are ignored.
func gitReachableReleaseTags() ([]releaseTag, error) {
	return gitReleaseTags(true)
}

// gitHeadReleaseTags returns the valid release tags that point to HEAD, sorted by name.
func gitHeadReleaseTags() ([]releaseTag, error) {
	return gitReleaseTags(false)
}

// gitHeadCommit returns the hash of the commit at HEAD.
func gitHeadCommit() (string, error) {
	repo, err := openGitRepository()
	if err != nil {
		return "", err
	}
	defer closeGitRepository(repo)

	head, err := repo.Head()
	if err != nil {
		return "", err
	}
	return head.Hash().String(), nil
}

func gitReleaseTags(reachable bool) ([]releaseTag, error) {
	repo, err := openGitRepository()
	if err != nil {
		return nil, err
	}
	defer closeGitRepository(repo)

	head, err := repo.Head()
	if err != nil {
		return nil, err
	}
	ancestors := map[plumbing.Hash]bool{head.Hash(): true}
	if reachable {
		ancestors, err = reachableCommits(repo, head.Hash())
		if err != nil {
			return nil, err
		}
	}

	refs, err := repo.Tags()
	if err != nil {
		return nil, err
	}
	defer refs.Close()

	var tags []releaseTag
	if err := refs.ForEach(func(ref *plumbing.Reference) error {
		tag, err := parseSelectedReleaseTag(ref.Name().Short())
		if err != nil {
			return nil //nolint:nilerr // malformed tags are not release tags
		}
		hash, err := tagCommitHash(repo, ref)
		if err != nil || !ancestors[hash] {
			return nil //nolint:nilerr // tags off HEAD's history are not candidates
		}
		tags = append(tags, tag)
		return nil
	}); err != nil {
		return nil, err
	}
	sort.Slice(tags, func(i, j int) bool { return tags[i].full < tags[j].full })
	return tags, nil
}

func gitUser() (string, error) {
	repo, err := openGitRepository()
	if err != nil {
		return "", err
	}
	defer closeGitRepository(repo)

	cfg, err := repo.Config()
	if err != nil {
		return "", err
	}
	if cfg.User.Name != "" {
		return cfg.User.Name, nil
	}

	for _, path := range gitGlobalConfigPaths() {
		name, err := gitConfigUserName(path)
		if err != nil {
			warn("could not read global git config %q: %v", path, err)
			continue
		}
		if name != "" {
			return name, nil
		}
	}

	for _, path := range gitSystemConfigPaths() {
		name, err := gitConfigUserName(path)
		if err != nil {
			warn("could not read system git config %q: %v", path, err)
			continue
		}
		if name != "" {
			return name, nil
		}
	}

	warn("git user.name is not set in local, global, or system git config")
	return "", nil
}

func gitConfigUserName(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	defer func() { _ = file.Close() }()

	cfg, err := gitconfig.ReadConfig(file)
	if err != nil {
		return "", err
	}
	return cfg.User.Name, nil
}

func gitGlobalConfigPaths() []string {
	if path, ok := os.LookupEnv("GIT_CONFIG_GLOBAL"); ok {
		if path == "" {
			return nil
		}
		return []string{path}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}

	paths := []string{filepath.Join(home, ".gitconfig")}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		paths = append(paths, filepath.Join(xdg, "git", "config"))
	} else {
		paths = append(paths, filepath.Join(home, ".config", "git", "config"))
	}
	return paths
}

func gitSystemConfigPaths() []string {
	if gitConfigNoSystem() {
		return nil
	}
	if path, ok := os.LookupEnv("GIT_CONFIG_SYSTEM"); ok {
		if path == "" {
			return nil
		}
		return []string{path}
	}

	if runtime.GOOS == "windows" {
		if path := os.Getenv("PROGRAMFILES"); path != "" {
			return []string{filepath.Join(path, "Git", "etc", "gitconfig")}
		}
		return nil
	}
	return []string{"/etc/gitconfig"}
}

func gitConfigNoSystem() bool {
	switch strings.ToLower(os.Getenv("GIT_CONFIG_NOSYSTEM")) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func gitOrigin() (string, error) {
	repo, err := openGitRepository()
	if err != nil {
		return "", err
	}
	defer closeGitRepository(repo)

	remote, err := repo.Remote("origin")
	if err != nil {
		return "", err
	}

	urls := remote.Config().URLs
	if len(urls) == 0 {
		return "", errors.New("origin remote has no URLs")
	}
	return urls[0], nil
}

func gitRepositoryFromOrigin(origin string) string {
	path := gitOriginPath(origin)
	path = strings.Trim(strings.TrimSpace(path), "/")
	path = strings.TrimSuffix(path, ".git")
	if path == "" {
		return ""
	}

	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return ""
	}

	repository := parts[len(parts)-2] + "/" + parts[len(parts)-1]
	if _, err := parseRepository(repository); err != nil {
		return ""
	}
	return repository
}

func gitServerURLFromOrigin(origin string) string {
	if parsed, err := url.Parse(origin); err == nil && parsed.Scheme != "" {
		if parsed.Scheme == "file" || parsed.Host == "" {
			return ""
		}
		switch parsed.Scheme {
		case "http", "https":
			return parsed.Scheme + "://" + parsed.Host
		default:
			if parsed.Hostname() == "" {
				return ""
			}
			return "https://" + parsed.Hostname()
		}
	}

	host := gitOriginSCPHost(origin)
	if host == "" {
		return ""
	}
	return "https://" + host
}

func gitOriginPath(origin string) string {
	if parsed, err := url.Parse(origin); err == nil && parsed.Scheme != "" {
		if parsed.Scheme == "file" || parsed.Host == "" {
			return ""
		}
		return parsed.Path
	}

	_, path, ok := strings.Cut(origin, ":")
	if ok && gitOriginSCPHost(origin) != "" {
		return path
	}
	return ""
}

func gitOriginSCPHost(origin string) string {
	prefix, _, ok := strings.Cut(origin, ":")
	if !ok || strings.Contains(prefix, "/") {
		return ""
	}

	host := prefix
	if _, value, ok := strings.Cut(host, "@"); ok {
		host = value
	}
	return host
}

// gitChangelog writes the changelog for tag to a temporary file and returns its path.
// links, when not nil, links pull request references in commit subjects to an upstream
// repository.
func gitChangelog(tag releaseTag, links *pullRequestLinker) (string, error) {
	repo, err := openGitRepository()
	if err != nil {
		return "", err
	}
	defer closeGitRepository(repo)

	lastTag, err := previousTag(repo, tag)
	if err != nil {
		return "", err
	}

	log, err := changelog(repo, lastTag, tag, links)
	if err != nil {
		return "", err
	}

	file, err := os.CreateTemp("", "flake-release-changelog-*")
	if err != nil {
		return "", err
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		deletePath(path)
		return "", err
	}
	if err := os.WriteFile(path, []byte(sortChangelog(log)), 0o600); err != nil {
		deletePath(path)
		return "", err
	}

	return path, nil
}

func openGitRepository() (*git.Repository, error) {
	return git.PlainOpenWithOptions(".", &git.PlainOpenOptions{
		DetectDotGit: true,
	})
}

func closeGitRepository(repo *git.Repository) {
	_ = repo.Close()
}

func previousTag(repo *git.Repository, tag releaseTag) (string, error) {
	tags, err := tagNames(repo)
	if err != nil {
		return "", err
	}
	selectedHash, err := revisionCommitHash(repo, tag.full)
	if err != nil {
		root, rootErr := rootCommit(repo)
		if rootErr != nil {
			return "", rootErr
		}
		return root.String(), nil
	}
	ancestors, err := reachableCommits(repo, selectedHash)
	if err != nil {
		return "", err
	}

	selectedFound := false
	var previous *releaseTag
	var previousHash plumbing.Hash
	for _, candidateName := range tags {
		candidate, err := parseSelectedReleaseTag(candidateName)
		if err != nil || candidate.namespace != tag.namespace {
			continue
		}
		candidateHash, err := revisionCommitHash(repo, candidate.full)
		if err != nil {
			continue
		}
		if candidate.full == tag.full {
			selectedFound = true
			continue
		}

		comparison := compareVersionTags(candidate.versionTag, tag.versionTag)
		if comparison == 0 {
			if candidateHash == selectedHash {
				continue
			}
			return "", fmt.Errorf("release tag %q has ambiguous equivalent tag %q on a different commit", tag.full, candidate.full)
		}
		if comparison > 0 || !ancestors[candidateHash] {
			continue
		}
		if previous == nil {
			value := candidate
			previous = &value
			previousHash = candidateHash
			continue
		}

		comparison = compareVersionTags(previous.versionTag, candidate.versionTag)
		if comparison == 0 {
			if previousHash == candidateHash {
				continue
			}
			return "", fmt.Errorf("release history for %q has ambiguous equivalent predecessor tags %q and %q on different commits", tag.full, previous.full, candidate.full)
		}
		if comparison < 0 {
			value := candidate
			previous = &value
			previousHash = candidateHash
		}
	}

	if selectedFound && previous != nil {
		return previous.full, nil
	}
	root, err := rootCommitFrom(repo, selectedHash)
	if err != nil {
		return "", err
	}
	return root.String(), nil
}

func changelog(repo *git.Repository, from string, to releaseTag, links *pullRequestLinker) (string, error) {
	fromHash, err := revisionCommitHash(repo, from)
	if err != nil {
		return "", err
	}
	toHash, err := revisionCommitHash(repo, to.full)
	if err != nil {
		return "", err
	}

	if fromHash == toHash {
		return "", nil
	}

	excluded, err := reachableCommits(repo, fromHash)
	if err != nil {
		return "", err
	}

	commits, err := commitHistory(repo, toHash)
	if err != nil {
		return "", err
	}

	var lines []string
	for _, commit := range commits {
		if excluded[commit.Hash] {
			continue
		}
		if to.namespace != "" {
			changed, err := commitChangesPath(commit, to.namespace)
			if err != nil {
				return "", err
			}
			if !changed {
				continue
			}
		}

		subject, _, _ := strings.Cut(commit.Message, "\n")
		subject = links.linkSubject(subject, commit.Hash.String())
		lines = append(lines, "* "+subject+" ("+commit.Hash.String()+")")
	}

	return strings.Join(lines, "\n"), nil
}

type treePathState struct {
	hash plumbing.Hash
	mode filemode.FileMode
}

func commitChangesPath(commit *object.Commit, path string) (bool, error) {
	tree, err := commit.Tree()
	if err != nil {
		return false, fmt.Errorf("load tree for commit %s: %w", commit.Hash, err)
	}
	current, err := treePathStateAt(tree, path)
	if err != nil {
		return false, fmt.Errorf("find path %q in commit %s: %w", path, commit.Hash, err)
	}

	var previous treePathState
	if commit.NumParents() > 0 {
		parent, err := commit.Parent(0)
		if err != nil {
			return false, fmt.Errorf("load first parent for commit %s: %w", commit.Hash, err)
		}
		parentTree, err := parent.Tree()
		if err != nil {
			return false, fmt.Errorf("load tree for parent %s: %w", parent.Hash, err)
		}
		previous, err = treePathStateAt(parentTree, path)
		if err != nil {
			return false, fmt.Errorf("find path %q in parent %s: %w", path, parent.Hash, err)
		}
	}

	return current != previous, nil
}

func treePathStateAt(tree *object.Tree, path string) (treePathState, error) {
	parts := strings.Split(path, "/")
	for index, part := range parts {
		entry, err := tree.FindEntry(part)
		if errors.Is(err, object.ErrEntryNotFound) {
			return treePathState{}, nil
		}
		if err != nil {
			return treePathState{}, err
		}
		if index == len(parts)-1 {
			return treePathState{hash: entry.Hash, mode: entry.Mode}, nil
		}
		if entry.Mode != filemode.Dir {
			return treePathState{}, nil
		}
		tree, err = tree.Tree(part)
		if err != nil {
			return treePathState{}, err
		}
	}
	return treePathState{}, nil
}

func reachableCommits(repo *git.Repository, from plumbing.Hash) (map[plumbing.Hash]bool, error) {
	commits, err := commitHistory(repo, from)
	if err != nil {
		return nil, err
	}

	hashes := map[plumbing.Hash]bool{}
	for _, commit := range commits {
		hashes[commit.Hash] = true
	}
	return hashes, nil
}

func commitHistory(repo *git.Repository, from plumbing.Hash) ([]*object.Commit, error) {
	pending := []plumbing.Hash{from}
	seen := map[plumbing.Hash]bool{}
	var commits []*object.Commit

	for len(pending) > 0 {
		hash := pending[0]
		pending = pending[1:]
		if seen[hash] {
			continue
		}
		seen[hash] = true

		commit, err := repo.CommitObject(hash)
		if err != nil {
			return nil, err
		}
		commits = append(commits, commit)
		pending = append(pending, commit.ParentHashes...)
	}

	sort.SliceStable(commits, func(i, j int) bool {
		left := commits[i]
		right := commits[j]
		if left.Committer.When.Equal(right.Committer.When) {
			return left.Hash.String() < right.Hash.String()
		}
		return left.Committer.When.After(right.Committer.When)
	})
	return commits, nil
}

func rootCommit(repo *git.Repository) (plumbing.Hash, error) {
	head, err := repo.Head()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return rootCommitFrom(repo, head.Hash())
}

func rootCommitFrom(repo *git.Repository, from plumbing.Hash) (plumbing.Hash, error) {
	commits, err := commitHistory(repo, from)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	var root plumbing.Hash
	for _, commit := range commits {
		if commit.NumParents() == 0 && (root == plumbing.ZeroHash || commit.Hash.String() < root.String()) {
			root = commit.Hash
		}
	}
	if root == plumbing.ZeroHash {
		return plumbing.ZeroHash, errors.New("no root commit found")
	}
	return root, nil
}

func tagNames(repo *git.Repository) ([]string, error) {
	tags, err := repo.Tags()
	if err != nil {
		return nil, err
	}
	defer tags.Close()

	var names []string
	if err := tags.ForEach(func(ref *plumbing.Reference) error {
		names = append(names, ref.Name().Short())
		return nil
	}); err != nil {
		return nil, err
	}
	return names, nil
}

func tagNamesByCommit(repo *git.Repository) (map[plumbing.Hash][]string, error) {
	tags, err := repo.Tags()
	if err != nil {
		return nil, err
	}
	defer tags.Close()

	tagged := map[plumbing.Hash][]string{}
	if err := tags.ForEach(func(ref *plumbing.Reference) error {
		hash, err := tagCommitHash(repo, ref)
		if err != nil {
			return err
		}
		tagged[hash] = append(tagged[hash], ref.Name().Short())
		return nil
	}); err != nil {
		return nil, err
	}
	return tagged, nil
}

func revisionCommitHash(repo *git.Repository, revision string) (plumbing.Hash, error) {
	if hash := plumbing.NewHash(revision); !hash.IsZero() {
		if _, err := repo.CommitObject(hash); err == nil {
			return hash, nil
		}
	}

	hash, err := repo.ResolveRevision(plumbing.Revision(revision))
	if err == nil {
		return objectCommitHash(repo, *hash)
	}

	ref, refErr := repo.Tag(revision)
	if refErr != nil {
		return plumbing.ZeroHash, err
	}
	return tagCommitHash(repo, ref)
}

func tagCommitHash(repo *git.Repository, ref *plumbing.Reference) (plumbing.Hash, error) {
	return objectCommitHash(repo, ref.Hash())
}

func objectCommitHash(repo *git.Repository, hash plumbing.Hash) (plumbing.Hash, error) {
	obj, err := repo.Object(plumbing.AnyObject, hash)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	switch obj := obj.(type) {
	case *object.Commit:
		return obj.Hash, nil
	case *object.Tag:
		commit, err := obj.Commit()
		if err != nil {
			return plumbing.ZeroHash, err
		}
		return commit.Hash, nil
	default:
		return plumbing.ZeroHash, errors.New("revision does not point to a commit")
	}
}

func sortVersionTags(tags []string) {
	sort.Slice(tags, func(i, j int) bool {
		return versionLess(tags[i], tags[j])
	})
}

func versionLess(left string, right string) bool {
	return compareVersionTags(left, right) < 0
}

func compareVersionTags(left string, right string) int {
	leftSemantic, leftValid := semanticVersion(left)
	rightSemantic, rightValid := semanticVersion(right)
	if leftValid && rightValid {
		return semver.Compare(leftSemantic, rightSemantic)
	}

	leftParts := versionParts(left)
	rightParts := versionParts(right)
	limit := max(len(rightParts), len(leftParts))
	for i := range limit {
		if i >= len(leftParts) {
			return -1
		}
		if i >= len(rightParts) {
			return 1
		}

		leftPart := leftParts[i]
		rightPart := rightParts[i]
		leftNum, leftErr := strconv.Atoi(leftPart)
		rightNum, rightErr := strconv.Atoi(rightPart)
		if leftErr == nil && rightErr == nil {
			if leftNum < rightNum {
				return -1
			}
			if leftNum > rightNum {
				return 1
			}
			continue
		}
		if leftPart < rightPart {
			return -1
		}
		if leftPart > rightPart {
			return 1
		}
	}
	return 0
}

func semanticVersion(value string) (string, bool) {
	value = parseReleaseTag(value).versionTag
	if !strings.HasPrefix(value, "v") {
		value = "v" + value
	}
	return value, semver.IsValid(value)
}

func versionParts(value string) []string {
	value = strings.TrimPrefix(value, "refs/tags/")
	value = strings.TrimPrefix(value, "v")

	var parts []string
	var current strings.Builder
	var currentDigit bool
	for i, r := range value {
		digit := r >= '0' && r <= '9'
		if i > 0 && (digit != currentDigit || (!digit && (r == '.' || r == '-' || r == '_' || r == '/'))) {
			if current.Len() > 0 {
				parts = append(parts, current.String())
				current.Reset()
			}
			currentDigit = digit
			if !digit && (r == '.' || r == '-' || r == '_' || r == '/') {
				continue
			}
		}
		currentDigit = digit
		if !digit && (r == '.' || r == '-' || r == '_' || r == '/') {
			continue
		}
		current.WriteRune(r)
	}
	if current.Len() > 0 {
		parts = append(parts, current.String())
	}
	return parts
}

func sortChangelog(log string) string {
	featRE := regexp.MustCompile(`^\* feat(\(.*\))?!?:`)
	fixRE := regexp.MustCompile(`^\* fix(\(.*\))?!?:`)
	bumpRE := regexp.MustCompile(`^\* bump(\(.*\))?!?:`)

	var feat, fix, other []string
	for _, line := range splitLines(log) {
		switch {
		case bumpRE.MatchString(line):
			continue
		case featRE.MatchString(line):
			feat = append(feat, line)
		case fixRE.MatchString(line):
			fix = append(fix, line)
		default:
			other = append(other, line)
		}
	}

	var sections []string
	addSection := func(heading string, lines []string) {
		if len(lines) == 0 {
			return
		}
		body := strings.Join(lines, "\n")
		if heading != "" {
			body = "## " + heading + "\n\n" + body
		}
		sections = append(sections, body)
	}
	addSection("Features", feat)
	addSection("Fixes", fix)
	// Other changes only need a heading to separate them from a preceding section.
	if len(sections) > 0 {
		addSection("Other", other)
	} else {
		addSection("", other)
	}
	if len(sections) == 0 {
		return ""
	}
	return strings.Join(sections, "\n\n") + "\n"
}

func splitLines(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(strings.TrimRight(value, "\n"), "\n")
}
