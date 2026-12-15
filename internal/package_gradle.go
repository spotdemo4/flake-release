package flakerelease

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

func preflightGradlePackage(set *packagePublicationSet, publication *packagePublication) error {
	if err := gradlePackageIdentity(set, publication); err != nil {
		return err
	}
	_, err := gradleInitScriptPath(set)
	return err
}

// gradlePackageIdentity requires Gradle and reads the package coordinates from the build.
func gradlePackageIdentity(set *packagePublicationSet, publication *packagePublication) error {
	if err := requireGradle(set, publication); err != nil {
		return err
	}
	group, name, version, err := parseGradleCoordinates(publication.dir, publication.manifest, publication.source)
	if err != nil {
		return err
	}
	if group == "" || name == "" {
		return fmt.Errorf("gradle project requires group and name (checked gradle.properties, settings.gradle, and %s)", filepath.Base(publication.manifest))
	}
	if version == "" {
		return fmt.Errorf("gradle project requires version (checked gradle.properties and %s)", filepath.Base(publication.manifest))
	}
	if err := requireStrictPackageVersion(version); err != nil {
		return fmt.Errorf("gradle package: %w", err)
	}
	publication.name = group + ":" + name
	publication.version = version
	return nil
}

func publishGradlePackage(set *packagePublicationSet, publication *packagePublication) error {
	initScript, err := gradleInitScriptPath(set)
	if err != nil {
		return err
	}
	executable, err := gradleExecutable(publication.dir)
	if err != nil {
		return err
	}
	args := []string{"--init-script", initScript}
	// A version the registry has only some of the publications of gets only the
	// missing ones, since the registry refuses the others as duplicates.
	if len(publication.publishTasks) > 0 {
		args = append(args, publication.publishTasks...)
	} else {
		args = append(args, "publishAllPublicationsToFlakeReleaseRepository")
	}
	args = append(args, "--no-daemon")
	return set.commands.run(commandOptions{
		name:    executable,
		args:    args,
		dir:     publication.dir,
		secrets: []string{set.cfg.packageRegistryToken},
	})
}

// mavenCoordinates are the group ID, artifact ID, and version of a Maven artifact.
type mavenCoordinates struct {
	groupID    string
	artifactID string
	version    string
}

// name returns the coordinates as a groupID:artifactID package name.
func (coordinates mavenCoordinates) name() string {
	return coordinates.groupID + ":" + coordinates.artifactID
}

func (coordinates mavenCoordinates) String() string {
	return coordinates.name() + ":" + coordinates.version
}

// gradlePublication is a Maven publication of a Gradle build, and the task that
// publishes only it to the git host's registry.
type gradlePublication struct {
	coordinates mavenCoordinates
	task        string
}

// gradlePublicationsTask is the task that gradlePublicationsInitScript adds to every
// project, and gradlePublicationPrefix starts each line it prints.
const (
	gradlePublicationsTask  = "flakeReleaseMavenPublications"
	gradlePublicationPrefix = "flake-release-maven-publication "
)

// gradlePublicationsInitScript adds a task to every project that prints the coordinates
// of the project's Maven publications, which publishAllPublicationsToFlakeReleaseRepository
// publishes, each followed by the path of the task that publishes only it, such as
// :runtime:publishMavenPublicationToFlakeReleaseRepository. Gradle names that task after
// the publication and the flakeRelease repository, capitalizing their first letters.
// The task reads them when it is configured, after every project is evaluated.
var gradlePublicationsInitScript = fmt.Sprintf(`allprojects {
    tasks.register("%s") {
        def publications = []
        def publishing = project.extensions.findByName("publishing")
        if (publishing != null) {
            publishing.publications.withType(org.gradle.api.publish.maven.MavenPublication).each { publication ->
                def name = publication.name.substring(0, 1).toUpperCase() + publication.name.substring(1)
                def task = "publish" + name + "PublicationToFlakeReleaseRepository"
                def path = project.path == ":" ? ":" + task : project.path + ":" + task
                publications << "${publication.groupId}:${publication.artifactId}:${publication.version} ${path}"
            }
        }
        doLast {
            publications.each { println("%s" + it) }
        }
    }
}
`, gradlePublicationsTask, gradlePublicationPrefix)

// gradlePublicationListing is the result of listing a Gradle build's Maven publications.
type gradlePublicationListing struct {
	publications []gradlePublication
	err          error
}

// listGradlePublications returns the coordinates of the Maven publications that the
// Gradle build publishes. It runs the build to list them once per source, so a listing
// that fails isn't retried for each registry.
func (set *packagePublicationSet) listGradlePublications(publication *packagePublication) ([]gradlePublication, error) {
	listing, ok := set.gradlePublications[publication.source]
	if !ok {
		listing.publications, listing.err = set.runGradlePublicationListing(publication)
		if set.gradlePublications == nil {
			set.gradlePublications = map[string]gradlePublicationListing{}
		}
		set.gradlePublications[publication.source] = listing
	}
	return listing.publications, listing.err
}

// runGradlePublicationListing runs gradlePublicationsTask in the publication's build.
func (set *packagePublicationSet) runGradlePublicationListing(publication *packagePublication) ([]gradlePublication, error) {
	path := filepath.Join(set.temporaryDir, "gradle-publications.gradle")
	if !isFile(path) {
		if err := os.WriteFile(path, []byte(gradlePublicationsInitScript), 0o600); err != nil {
			return nil, err
		}
	}
	executable, err := gradleExecutable(publication.dir)
	if err != nil {
		return nil, err
	}
	output, err := set.commands.capture(commandOptions{
		name:    executable,
		args:    []string{"--init-script", path, gradlePublicationsTask, "--quiet", "--no-daemon"},
		dir:     publication.dir,
		secrets: []string{set.cfg.packageRegistryToken, set.cfg.mavenCentralToken},
	})
	if err != nil {
		return nil, fmt.Errorf("listing gradle publications: %w", err)
	}
	return parseGradlePublications(output)
}

// parseGradlePublications reads the coordinates and publish tasks that
// gradlePublicationsTask prints.
func parseGradlePublications(output string) ([]gradlePublication, error) {
	var publications []gradlePublication
	for line := range strings.SplitSeq(output, "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), gradlePublicationPrefix)
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) != 2 || !strings.HasPrefix(fields[1], ":") {
			return nil, fmt.Errorf("gradle publication %q has no publish task", value)
		}
		parts := strings.Split(fields[0], ":")
		if len(parts) != 3 || slices.Contains(parts, "") || slices.Contains(parts, "null") {
			return nil, fmt.Errorf("gradle publication %q has incomplete coordinates", fields[0])
		}
		publication := gradlePublication{
			coordinates: mavenCoordinates{groupID: parts[0], artifactID: parts[1], version: parts[2]},
			task:        fields[1],
		}
		if !slices.Contains(publications, publication) {
			publications = append(publications, publication)
		}
	}
	if len(publications) == 0 {
		return nil, errors.New("gradle build has no Maven publications")
	}
	return publications, nil
}

func requireGradle(set *packagePublicationSet, publication *packagePublication) error {
	if isFile(filepath.Join(publication.dir, "gradlew")) {
		return nil
	}
	return set.commands.require("gradle")
}

func gradleExecutable(dir string) (string, error) {
	wrapper := filepath.Join(dir, "gradlew")
	if isFile(wrapper) {
		return wrapper, nil
	}
	return "gradle", nil
}

func gradleInitScriptPath(set *packagePublicationSet) (string, error) {
	path := filepath.Join(set.temporaryDir, "gradle-init.gradle")
	if isFile(path) {
		return path, nil
	}
	registry := strings.TrimRight(set.registryURL(packageGradle), "/")
	token := set.cfg.packageRegistryToken
	content := generateGradleInitScript(registry, token)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func generateGradleInitScript(registry string, token string) string {
	return generateGradleRepositoryInitScript(registry, fmt.Sprintf(`
                    credentials(org.gradle.api.credentials.HttpHeaderCredentials) {
                        name = "Authorization"
                        value = "token %s"
                    }
                    authentication {
                        header(org.gradle.authentication.http.HttpHeaderAuthentication)
                    }`, gradleEscape(token)))
}

// generateGradleRepositoryInitScript adds the flakeRelease publishing repository at
// registry, configured further by the Groovy statements in configuration.
func generateGradleRepositoryInitScript(registry string, configuration string) string {
	// Use Groovy init script that works for both Groovy and Kotlin DSL projects
	return fmt.Sprintf(`allprojects {
    afterEvaluate {
        def publishing = extensions.findByName("publishing")
        if (publishing != null) {
            publishing.repositories {
                maven {
                    name = "flakeRelease"
                    url = uri("%s")%s
                }
            }
        }
    }
}
`, gradleEscape(registry), configuration)
}

func gradleEscape(value string) string {
	// Escape for Groovy double-quoted string
	replacer := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		`$`, `\$`,
	)
	return replacer.Replace(value)
}

func parseGradleCoordinates(dir string, manifest string, source string) (string, string, string, error) {
	_ = source
	props := map[string]string{}
	if data, err := os.ReadFile(filepath.Join(dir, "gradle.properties")); err == nil {
		props = parsePropertiesContent(string(data))
	}
	buildContent := ""
	if data, err := os.ReadFile(manifest); err == nil {
		buildContent = string(data)
	}
	settingsContent := ""
	for _, candidate := range []string{"settings.gradle", "settings.gradle.kts"} {
		if data, err := os.ReadFile(filepath.Join(dir, candidate)); err == nil {
			settingsContent = string(data)
			break
		}
	}
	// group
	group := findGradleString(buildContent, []string{
		`(?m)^\s*(?:project\.)?group\s*(?:=\s*)?["']([^"']+)["']`,
	})
	if group == "" {
		group = strings.TrimSpace(props["group"])
	}
	// version; anchored so plugin declarations like `kotlin("jvm") version "x"` are skipped
	version := findGradleString(buildContent, []string{
		`(?m)^\s*(?:project\.)?version\s*(?:=\s*)?["']([^"']+)["']`,
	})
	if version == "" {
		version = strings.TrimSpace(props["version"])
	}
	// name / artifactId
	name := ""
	// try settings first
	if settingsContent != "" {
		name = findGradleString(settingsContent, []string{
			`(?m)^\s*rootProject\.name\s*(?:=\s*)?["']([^"']+)["']`,
		})
	}
	if name == "" {
		name = findGradleString(buildContent, []string{
			`(?m)^\s*archivesBaseName\s*(?:=\s*)?["']([^"']+)["']`,
			`(?m)^\s*artifactId\s*(?:=\s*)?["']([^"']+)["']`,
			`(?m)^\s*archivesName\s*(?:=\s*)?["']([^"']+)["']`,
		})
	}
	if name == "" {
		name = strings.TrimSpace(props["archivesBaseName"])
	}
	if name == "" {
		name = strings.TrimSpace(props["name"])
	}
	// Trim possible property placeholders - require explicit
	if strings.Contains(group, "${") || strings.Contains(name, "${") || strings.Contains(version, "${") {
		return "", "", "", fmt.Errorf("gradle group/name/version contains unresolved property placeholder; set explicit values in gradle.properties or build file")
	}
	return strings.TrimSpace(group), strings.TrimSpace(name), strings.TrimSpace(version), nil
}

func parsePropertiesContent(content string) map[string]string {
	result := map[string]string{}
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		// Handle line continuation?
		var key, value string
		if before, after, ok := strings.Cut(line, "="); ok {
			key = strings.TrimSpace(before)
			value = strings.TrimSpace(after)
		} else if before, after, ok := strings.Cut(line, ":"); ok {
			key = strings.TrimSpace(before)
			value = strings.TrimSpace(after)
		} else if before, after, ok := strings.Cut(line, " "); ok {
			key = strings.TrimSpace(before)
			value = strings.TrimSpace(after)
		} else {
			continue
		}
		// Remove possible escaped characters? keep simple
		result[key] = value
	}
	return result
}

var gradleFindCache = map[string]*regexp.Regexp{}

func findGradleString(content string, patterns []string) string {
	for _, pattern := range patterns {
		re, ok := gradleFindCache[pattern]
		if !ok {
			re = regexp.MustCompile(pattern)
			gradleFindCache[pattern] = re
		}
		if match := re.FindStringSubmatch(content); len(match) > 1 {
			return strings.TrimSpace(match[1])
		}
	}
	return ""
}
