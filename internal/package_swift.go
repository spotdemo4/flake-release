package flakerelease

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// swiftRegistryAccept is the media type of the Swift package registry API's JSON
// responses, which Forgejo and Gitea require of clients that send an Accept header.
const swiftRegistryAccept = "application/vnd.swift.registry.v1+json"

// swiftMetadataFile is the release metadata that `swift package-registry publish` sends
// along with a package, when the package has it.
const swiftMetadataFile = "package-metadata.json"

var (
	// swiftScopePattern and swiftNamePattern are the scopes and names that the Swift
	// package registry specification allows, which Forgejo and Gitea enforce.
	swiftScopePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}$`)
	swiftNamePattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-_]{0,99}$`)
	// swiftPackageName matches the name passed to the Package initializer, which is its
	// first argument, in source whose string literals are blanked out.
	swiftPackageName = regexp.MustCompile(`\bPackage\s*\(\s*name\s*:\s*"([^"\n]*)"`)
	// swiftRegistryDependency matches a dependency on a package from a registry.
	swiftRegistryDependency = regexp.MustCompile(`\.package\s*\(\s*id\s*:\s*"([^"\n]*)"`)
)

// preflightSwiftPackage reads the package's name from its Package.swift, and archives
// its directory as the registry's source archive. The package is published in the
// PACKAGE_REGISTRY_OWNER scope.
func preflightSwiftPackage(set *packagePublicationSet, publication *packagePublication) error {
	scope := set.cfg.packageRegistryOwner
	if !swiftScopePattern.MatchString(scope) {
		return fmt.Errorf("swift packages are published in the PACKAGE_REGISTRY_OWNER scope, but %q is not a valid Swift package scope of up to 39 letters, digits, and hyphens, not starting with a hyphen", scope)
	}
	data, err := os.ReadFile(publication.manifest)
	if err != nil {
		return err
	}
	manifest := parseSwiftSource(string(data))
	name, err := manifest.name()
	if err != nil {
		return err
	}
	if !swiftNamePattern.MatchString(name) {
		return fmt.Errorf("swift package name %q is not a valid registry name of up to 100 letters, digits, hyphens, and underscores, starting with a letter or digit", name)
	}

	version := set.releaseTag.version
	if err := requireStrictPackageVersion(version); err != nil {
		return fmt.Errorf("swift package: %w", err)
	}
	// Forgejo drops a version's prerelease and build metadata, so a prerelease would
	// take the place of its release.
	if set.provider == releaseForgejo && strings.ContainsAny(version, "-+") {
		return fmt.Errorf("swift package version %q has prerelease or build metadata, which Forgejo would drop and publish as its release version", version)
	}

	publication.name = scope + "." + name
	publication.version = version
	// Swift package identities are case-insensitive.
	publication.manifestName = strings.ToLower(publication.name)
	publication.dependencies = nil
	for _, literal := range manifest.literals(swiftRegistryDependency) {
		publication.dependencies = append(publication.dependencies, strings.ToLower(literal))
	}

	if metadata := filepath.Join(publication.dir, swiftMetadataFile); isFile(metadata) {
		contents, err := os.ReadFile(metadata)
		if err != nil {
			return err
		}
		var object map[string]any
		if err := json.Unmarshal(contents, &object); err != nil {
			return fmt.Errorf("%s is not a JSON object: %w", swiftMetadataFile, err)
		}
	}

	// SwiftPM unpacks a source archive by removing its single top-level directory, which
	// `swift package archive-source` names after the archive.
	root := publication.name + "-" + version
	archive := filepath.Join(set.temporaryDir, fmt.Sprintf("swift-%s.zip", root))
	if err := zipDirectory(publication.dir, archive, root); err != nil {
		return fmt.Errorf("archiving swift package: %w", err)
	}
	publication.artifacts = []string{archive}
	return nil
}

// swiftSource is Swift source that is read rather than evaluated. text is the source
// with its comments blanked out, and code is text with the contents of its string
// literals blanked out too, so that patterns only match code, at the same offsets.
type swiftSource struct {
	text string
	code string
}

// literals returns the contents of the string literals that pattern's first group
// matches in code.
func (source swiftSource) literals(pattern *regexp.Regexp) []string {
	var literals []string
	for _, match := range pattern.FindAllStringSubmatchIndex(source.code, -1) {
		literals = append(literals, source.text[match[2]:match[3]])
	}
	return literals
}

// name returns the name passed to the Package initializer, which must be a string
// literal, since the manifest isn't evaluated.
func (source swiftSource) name() (string, error) {
	names := source.literals(swiftPackageName)
	if len(names) == 0 {
		return "", errors.New(`can't read the package name from Package.swift; pass it to Package as a string literal, as in Package(name: "MyLibrary", ...)`)
	}
	for _, name := range names[1:] {
		if name != names[0] {
			return "", fmt.Errorf("the Package initializer in Package.swift is passed both %q and %q as its name", names[0], name)
		}
	}
	return names[0], nil
}

// parseSwiftSource blanks out the comments of Swift source, and for code the contents of
// its string literals, which may contain comment delimiters such as in URLs. Newlines are
// kept, and other bytes are replaced with spaces, so that offsets line up.
func parseSwiftSource(source string) swiftSource {
	text := []byte(source)
	code := []byte(source)
	blank := func(buffer []byte, start int, end int) {
		for i := start; i < end; i++ {
			if buffer[i] != '\n' {
				buffer[i] = ' '
			}
		}
	}
	for i := 0; i < len(source); {
		switch {
		case strings.HasPrefix(source[i:], "//"):
			end := strings.IndexByte(source[i:], '\n')
			if end < 0 {
				end = len(source) - i
			}
			blank(text, i, i+end)
			blank(code, i, i+end)
			i += end
		case strings.HasPrefix(source[i:], "/*"):
			// Swift block comments nest.
			start, depth := i, 0
			for i < len(source) {
				switch {
				case strings.HasPrefix(source[i:], "/*"):
					depth++
					i += 2
				case strings.HasPrefix(source[i:], "*/"):
					depth--
					i += 2
				default:
					i++
				}
				if depth == 0 {
					break
				}
			}
			blank(text, start, i)
			blank(code, start, i)
		case source[i] == '"' || source[i] == '#':
			contentStart, contentEnd, end := swiftStringLiteral(source, i)
			blank(code, contentStart, contentEnd)
			i = end
		default:
			i++
		}
	}
	return swiftSource{text: string(text), code: string(code)}
}

// swiftStringLiteral returns the offsets of the contents of the string literal starting
// at start, and of its end, for raw strings delimited by #s and multi-line strings
// delimited by three quotes too. A # that doesn't start a raw string, as in #if, is not a
// literal, so its contents are empty and it ends at the next byte.
func swiftStringLiteral(source string, start int) (int, int, int) {
	hashes := 0
	for start+hashes < len(source) && source[start+hashes] == '#' {
		hashes++
	}
	open := start + hashes
	if open >= len(source) || source[open] != '"' {
		return start + 1, start + 1, start + 1
	}
	quotes := `"`
	if strings.HasPrefix(source[open:], `"""`) {
		quotes = `"""`
	}
	closing := quotes + strings.Repeat("#", hashes)
	contentStart := open + len(quotes)
	for i := contentStart; i < len(source); i++ {
		switch {
		case hashes == 0 && source[i] == '\\':
			i++
		case quotes == `"` && source[i] == '\n':
			return contentStart, i, i
		case strings.HasPrefix(source[i:], closing):
			return contentStart, i, i + len(closing)
		}
	}
	return contentStart, len(source), len(source)
}

// swiftPackageURL returns the registry URL of the publication's version.
func (set *packagePublicationSet) swiftPackageURL(publication *packagePublication) (string, error) {
	scope, name, ok := strings.Cut(publication.name, ".")
	if !ok {
		return "", fmt.Errorf("swift package %q has no scope", publication.name)
	}
	return set.registryURL(packageSwift) + url.PathEscape(scope) + "/" + url.PathEscape(name) + "/" + url.PathEscape(publication.version), nil
}

// publishSwiftPackage uploads the source archive, along with the package's release
// metadata when it has one.
func publishSwiftPackage(set *packagePublicationSet, publication *packagePublication) error {
	if len(publication.artifacts) != 1 {
		return fmt.Errorf("swift package archive was not prepared")
	}
	endpoint, err := set.swiftPackageURL(publication)
	if err != nil {
		return err
	}
	metadata := ""
	if path := filepath.Join(publication.dir, swiftMetadataFile); isFile(path) {
		metadata = path
	}
	body, contentType, err := swiftPublishBody(publication.artifacts[0], metadata)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	_, err = httpRequest(httpRequestOptions{
		method:      http.MethodPut,
		url:         endpoint,
		token:       set.cfg.packageRegistryToken,
		authScheme:  tokenAuthScheme,
		accept:      swiftRegistryAccept,
		contentType: contentType,
		body:        body,
	})
	return err
}

// swiftPublishBody returns the multipart body of a Swift registry publish request: the
// source archive, and the release metadata from the file at metadata unless it is empty.
func swiftPublishBody(archive string, metadata string) (io.ReadCloser, string, error) {
	files := []struct {
		field, path, contentType string
	}{{"source-archive", archive, "application/zip"}}
	if metadata != "" {
		files = append(files, struct{ field, path, contentType string }{"metadata", metadata, jsonAccept})
	}
	for _, file := range files {
		if _, err := os.Stat(file.path); err != nil {
			return nil, "", err
		}
	}

	reader, writer := io.Pipe()
	multipartWriter := multipart.NewWriter(writer)
	go func() {
		for _, file := range files {
			header := textproto.MIMEHeader{}
			header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, file.field, filepath.Base(file.path)))
			header.Set("Content-Type", file.contentType)
			part, err := multipartWriter.CreatePart(header)
			if err == nil {
				err = copyFileTo(part, file.path)
			}
			if err != nil {
				_ = writer.CloseWithError(err)
				return
			}
		}
		_ = writer.CloseWithError(multipartWriter.Close())
	}()
	return reader, multipartWriter.FormDataContentType(), nil
}

func copyFileTo(destination io.Writer, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	_, err = io.Copy(destination, file)
	return err
}

// lookupSwiftRegistry looks the package version up in the Swift registry.
func lookupSwiftRegistry(set *packagePublicationSet, publication *packagePublication) (registryVersion, error) {
	endpoint, err := set.swiftPackageURL(publication)
	if err != nil {
		return registryVersion{}, err
	}
	token := set.cfg.packageRegistryToken
	lookup := registryLookup{url: endpoint, accept: swiftRegistryAccept, secrets: []string{token}}
	if token != "" {
		lookup.authorization = tokenAuthScheme + " " + token
	}
	_, found, err := lookup.find()
	return registryVersion{served: found}, err
}
