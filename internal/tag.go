package flakerelease

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

// releaseGroup is a release tag and the packages whose version it releases.
type releaseGroup struct {
	tag      releaseTag
	packages []releasePackagePlan
	// err is why the group can't be released, or nil. A package that can't be evaluated, or
	// whose tag can't be resolved, has its own group without a tag, so that it fails without
	// stopping the other releases.
	err error
}

// name returns the group's tag, or its package when it has no tag.
func (group releaseGroup) name() string {
	if group.tag.full == "" && len(group.packages) > 0 {
		return group.packages[0].pkg
	}
	return group.tag.full
}

// tagHint is the tag named by TAG or a CI tag event.
type tagHint struct {
	tag releaseTag
	// filter is set for an unscoped CI tag, which only selects the packages whose version
	// matches it, or that have their own scoped tag on HEAD. Each of them is released to
	// its own tag among those on HEAD, with the CI tag as the fallback for packages whose
	// version matches it and that set no meta.releaseNamespace, so one base tag can
	// trigger a monorepo's scoped releases, even for packages versioned apart from it.
	filter bool
}

// releaseTagHint returns the tag named by TAG or a CI tag event, or "" when neither
// names one, and whether it came from the CI event. Branch and other non-tag events
// give no hint, so every package is released to the tag for its own version.
func releaseTagHint() (string, bool, error) {
	if tag := os.Getenv("TAG"); tag != "" {
		return tag, false, nil
	}

	refName := os.Getenv("GITHUB_REF_NAME")
	ref := os.Getenv("GITHUB_REF")
	if !strings.HasPrefix(ref, "refs/tags/") {
		return "", false, nil
	}
	if refName == "" || ref != "refs/tags/"+refName {
		return "", false, fmt.Errorf("release event must identify one exact tag; got GITHUB_REF_NAME=%q GITHUB_REF=%q", refName, ref)
	}
	return refName, true, nil
}

// newTagHint parses the tag hint. Only an unscoped CI tag filters by version; TAG and
// scoped CI tags release every package whose version matches to that tag.
func newTagHint(name string, fromCI bool) (*tagHint, error) {
	if name == "" {
		return nil, nil
	}
	tag, err := parseSelectedReleaseTag(name)
	if err != nil {
		return nil, err
	}
	return &tagHint{tag: tag, filter: fromCI && tag.namespace == ""}, nil
}

// packageTagVersions returns the versions a package can be released under: its
// version, and its image tag for container images.
func packageTagVersions(plan releasePackagePlan) []string {
	var versions []string
	for _, version := range []string{plan.version, plan.imageTag} {
		if version != "" && !slices.Contains(versions, version) {
			versions = append(versions, version)
		}
	}
	return versions
}

// packageSourcePath returns a package's source directory relative to the root of its
// src, or "" when it is unknown or the root itself.
type packageSourcePath func(releasePackagePlan) string

// packageSkip is why a package has no release tag and is not released.
type packageSkip struct {
	reason string
	// untagged is set when an unscoped CI tag selected the package out, since neither it
	// nor a tag on HEAD for the package's release namespace or source directory has the
	// package's version.
	untagged bool
}

// resolvePackageTag finds the release tag for a package from its version. A non-empty
// skip reason means the package has no release tag and is not released; an error means
// its tag is ambiguous or its meta.releaseNamespace is invalid.
//
// A package that sets meta.releaseNamespace is only released to a tag in that
// namespace; see namespacePackageTag.
//
// With a hint from TAG or a scoped CI tag, only packages whose version matches the hint
// are released to it. Otherwise the package is released to the tag in tags whose version
// matches its own. An unscoped CI tag is the fallback when no scoped tag matches, and a
// package whose version differs from it is only released to a scoped tag in tags for
// its source directory, so it is released only when its own tag was created with the CI
// tag. When several tags match, the one whose namespace contains the package's source
// directory is chosen, then the one whose namespace ends in the package's pname.
func resolvePackageTag(plan releasePackagePlan, hint *tagHint, tags []releaseTag, sourcePath packageSourcePath) (releaseTag, packageSkip, error) {
	if plan.releaseNamespaceErr != nil {
		return releaseTag{}, packageSkip{}, fmt.Errorf("%s: %w", plan.pkg, plan.releaseNamespaceErr)
	}
	versions := packageTagVersions(plan)
	if len(versions) == 0 {
		return releaseTag{}, packageSkip{reason: "package has no version"}, nil
	}
	if plan.releaseNamespace != "" {
		return namespacePackageTag(plan, versions, hint, tags)
	}
	quoted := quoteVersions(versions)

	var fallback *releaseTag
	if hint != nil {
		if !slices.Contains(versions, hint.tag.version) {
			if hint.filter {
				if tag, ok := sourcePathTag(plan, versions, tags, sourcePath); ok {
					return tag, packageSkip{}, nil
				}
				return releaseTag{}, packageSkip{
					reason:   fmt.Sprintf("version %s does not match git tag %q or a tag on HEAD for its source directory", quoted, hint.tag.full),
					untagged: true,
				}, nil
			}
			return releaseTag{}, packageSkip{reason: fmt.Sprintf("version %s does not match git tag %q", quoted, hint.tag.full)}, nil
		}
		if !hint.filter {
			return hint.tag, packageSkip{}, nil
		}
		versions = []string{hint.tag.version}
		quoted = quoteVersions(versions)
		fallback = &hint.tag
	}

	var candidates []releaseTag
	for _, tag := range tags {
		if slices.Contains(versions, tag.version) {
			candidates = append(candidates, tag)
		}
	}
	if fallback != nil && !slices.ContainsFunc(candidates, func(tag releaseTag) bool { return tag.full == fallback.full }) {
		candidates = append(candidates, *fallback)
	}
	switch len(candidates) {
	case 0:
		return releaseTag{}, packageSkip{reason: fmt.Sprintf("no git tag found for version %s", quoted)}, nil
	case 1:
		return candidates[0], packageSkip{}, nil
	}

	if sourcePath != nil {
		if tag, ok := tagContainingPath(candidates, sourcePath(plan)); ok {
			return tag, packageSkip{}, nil
		}
	}
	if plan.pname != "" {
		var named []releaseTag
		for _, tag := range candidates {
			if namespaceName(tag.namespace) == plan.pname {
				named = append(named, tag)
			}
		}
		if len(named) == 1 {
			return named[0], packageSkip{}, nil
		}
	}
	if fallback != nil {
		return *fallback, packageSkip{}, nil
	}

	names := make([]string, 0, len(candidates))
	for _, tag := range candidates {
		names = append(names, tag.full)
	}
	slices.Sort(names)
	return releaseTag{}, packageSkip{}, fmt.Errorf("%s version %s matches multiple git tags (%s); set TAG to choose one", plan.pkg, quoted, strings.Join(names, ", "))
}

// namespacePackageTag finds the release tag for a package that sets
// meta.releaseNamespace among the tags in that namespace, ignoring its source directory
// and pname. With TAG or a scoped CI tag, the package is released to it only when it has
// the namespace and one of versions. With an unscoped CI tag, the package is released to
// its tag on HEAD, and never to the CI tag itself, so a package whose version happens to
// match the CI tag is not released without its own tag.
func namespacePackageTag(plan releasePackagePlan, versions []string, hint *tagHint, tags []releaseTag) (releaseTag, packageSkip, error) {
	namespace := plan.releaseNamespace
	quoted := quoteVersions(versions)
	if hint != nil && !hint.filter {
		if hint.tag.namespace != namespace {
			return releaseTag{}, packageSkip{reason: fmt.Sprintf("release namespace %q does not match git tag %q", namespace, hint.tag.full)}, nil
		}
		if !slices.Contains(versions, hint.tag.version) {
			return releaseTag{}, packageSkip{reason: fmt.Sprintf("version %s does not match git tag %q", quoted, hint.tag.full)}, nil
		}
		return hint.tag, packageSkip{}, nil
	}

	var candidates []releaseTag
	for _, tag := range tags {
		if tag.namespace == namespace && slices.Contains(versions, tag.version) {
			candidates = append(candidates, tag)
		}
	}
	switch len(candidates) {
	case 0:
		if hint != nil {
			return releaseTag{}, packageSkip{
				reason:   fmt.Sprintf("no git tag on HEAD for version %s in release namespace %q", quoted, namespace),
				untagged: true,
			}, nil
		}
		return releaseTag{}, packageSkip{reason: fmt.Sprintf("no git tag found for version %s in release namespace %q", quoted, namespace)}, nil
	case 1:
		return candidates[0], packageSkip{}, nil
	}

	names := make([]string, 0, len(candidates))
	for _, tag := range candidates {
		names = append(names, tag.full)
	}
	slices.Sort(names)
	return releaseTag{}, packageSkip{}, fmt.Errorf("%s version %s matches multiple git tags (%s); set TAG to choose one", plan.pkg, quoted, strings.Join(names, ", "))
}

// validateReleaseNamespace checks that a meta.releaseNamespace value is a tag namespace:
// a repository path, such as "server" or "packages/api", that can prefix a version in
// a valid tag name.
func validateReleaseNamespace(namespace string) error {
	if namespace == "" {
		return errors.New("meta.releaseNamespace must not be empty")
	}
	if strings.HasPrefix(namespace, "/") || strings.HasSuffix(namespace, "/") || strings.Contains(namespace, "//") {
		return fmt.Errorf("meta.releaseNamespace %q must be a repository path without leading, trailing or repeated slashes", namespace)
	}
	if slices.ContainsFunc(strings.Split(namespace, "/"), func(segment string) bool { return segment == "." || segment == ".." }) {
		return fmt.Errorf("meta.releaseNamespace %q must not contain . or .. path segments", namespace)
	}
	if _, err := parseSelectedReleaseTag(namespace + "/v0"); err != nil {
		return fmt.Errorf("meta.releaseNamespace %q is not a valid tag namespace: %w", namespace, err)
	}
	return nil
}

// sourcePathTag returns the tag in tags with one of versions whose namespace is the
// package's source directory or the nearest directory above it. The pname is not
// considered, so an unrelated tag that happens to share a version can't select it.
func sourcePathTag(plan releasePackagePlan, versions []string, tags []releaseTag, sourcePath packageSourcePath) (releaseTag, bool) {
	if sourcePath == nil {
		return releaseTag{}, false
	}
	var candidates []releaseTag
	for _, tag := range tags {
		if tag.namespace != "" && slices.Contains(versions, tag.version) {
			candidates = append(candidates, tag)
		}
	}
	if len(candidates) == 0 {
		return releaseTag{}, false
	}
	return tagContainingPath(candidates, sourcePath(plan))
}

// releasedTagForPath returns the tag in tags with version for the directory at path, a
// repository path that is "" for the root: the tag whose namespace is path or the
// nearest directory above it, as in tag resolution, or an unscoped tag for the root.
func releasedTagForPath(tags []releaseTag, version string, path string) (releaseTag, bool) {
	var candidates []releaseTag
	for _, tag := range tags {
		if tag.version == version {
			candidates = append(candidates, tag)
		}
	}
	if path == "" {
		for _, tag := range candidates {
			if tag.namespace == "" {
				return tag, true
			}
		}
		return releaseTag{}, false
	}
	return tagContainingPath(candidates, path)
}

// tagContainingPath returns the tag whose namespace is the longest one that equals path
// or is a directory above it. Unscoped tags never match, since their namespace says
// nothing about where a package lives.
func tagContainingPath(tags []releaseTag, path string) (releaseTag, bool) {
	path = strings.Trim(path, "/")
	if path == "" {
		return releaseTag{}, false
	}
	var best []releaseTag
	for _, tag := range tags {
		if tag.namespace == "" || (path != tag.namespace && !strings.HasPrefix(path, tag.namespace+"/")) {
			continue
		}
		switch {
		case len(best) == 0 || len(tag.namespace) > len(best[0].namespace):
			best = []releaseTag{tag}
		case len(tag.namespace) == len(best[0].namespace):
			best = append(best, tag)
		}
	}
	if len(best) != 1 {
		return releaseTag{}, false
	}
	return best[0], true
}

// groupReleasePackages resolves each package's release tag and groups the packages by
// tag, in the order their tags are first resolved. A package that could not be evaluated
// or whose tag can't be resolved gets a group of its own with the error. It also reports
// whether every package was skipped only because an unscoped CI tag selected it out.
func groupReleasePackages(plans []releasePackagePlan, hint *tagHint, tags []releaseTag, sourcePath packageSourcePath) ([]releaseGroup, bool) {
	section("Matching release tags")
	var groups []releaseGroup
	untagged := 0
	for _, plan := range plans {
		if plan.err != nil {
			groups = append(groups, releaseGroup{packages: []releasePackagePlan{plan}, err: plan.err})
			continue
		}
		item("%s", plan.pkg)
		tag, skip, err := resolvePackageTag(plan, hint, tags, sourcePath)
		if err != nil {
			itemWarn("%v", err)
			groups = append(groups, releaseGroup{packages: []releasePackagePlan{plan}, err: err})
			continue
		}
		if skip.reason != "" {
			itemWarn("%s; skipping", skip.reason)
			if skip.untagged {
				untagged++
			}
			continue
		}
		detail("tag: %s", tag.full)

		index := slices.IndexFunc(groups, func(group releaseGroup) bool { return group.err == nil && group.tag.full == tag.full })
		if index < 0 {
			groups = append(groups, releaseGroup{tag: tag})
			index = len(groups) - 1
		}
		groups[index].packages = append(groups[index].packages, plan)
	}
	return groups, len(plans) > 0 && untagged == len(plans)
}

// namespaceName returns the last path segment of a tag namespace.
func namespaceName(namespace string) string {
	return namespace[strings.LastIndexByte(namespace, '/')+1:]
}

func quoteVersions(versions []string) string {
	quoted := make([]string, 0, len(versions))
	for _, version := range versions {
		quoted = append(quoted, fmt.Sprintf("%q", version))
	}
	return strings.Join(quoted, " or ")
}
