package flakerelease

import (
	"archive/zip"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSwiftManifestName(t *testing.T) {
	for _, test := range []struct {
		name     string
		manifest string
		want     string
		err      string
	}{
		{
			name: "standard",
			manifest: `// swift-tools-version:5.9
import PackageDescription

let package = Package(
    name: "MyLib",
    products: [.library(name: "MyLib", targets: ["MyLib"])],
    dependencies: [.package(url: "https://github.com/apple/swift-log", from: "1.0.0")]
)
`,
			want: "MyLib",
		},
		{
			name: "commented out initializers",
			manifest: `// let package = Package(name: "Line")
/* let package = Package(name: "Block /* nested */ still a comment") */
let url = "https://example.com/*not a comment*/"
let package = Package(name: "Real", targets: [])`,
			want: "Real",
		},
		{
			name:     "raw and multi-line strings",
			manifest: "let a = #\"Package(name: \"Raw\")\"#\nlet b = \"\"\"\nPackage(name: \"Multi\")\n\"\"\"\n#if os(Linux)\nlet package = PackageDescription.Package(name:\"swift-thing\")\n#endif\n",
			want:     "swift-thing",
		},
		{
			name:     "same name twice",
			manifest: "#if os(Linux)\nlet package = Package(name: \"A\")\n#else\nlet package = Package(name: \"A\", platforms: [.macOS(.v13)])\n#endif\n",
			want:     "A",
		},
		{
			name:     "different names",
			manifest: "#if os(Linux)\nlet package = Package(name: \"A\")\n#else\nlet package = Package(name: \"B\")\n#endif\n",
			err:      `passed both "A" and "B"`,
		},
		{
			name:     "not a literal",
			manifest: "let name = \"A\"\nlet package = Package(name: name)\n",
			err:      "string literal",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseSwiftSource(test.manifest).name()
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) {
					t.Fatalf("name() = %q, %v; want error containing %q", got, err, test.err)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("name() = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func writeSwiftTestPackage(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "Package.swift"), `// swift-tools-version:5.9
import PackageDescription

let package = Package(
    name: "`+name+`",
    dependencies: [
        .package(id: "Owner.Core", from: "1.0.0"),
        // .package(id: "owner.commented", from: "1.0.0"),
        .package(url: "https://github.com/apple/swift-log", from: "1.0.0"),
    ],
    targets: [.target(name: "MyLib")]
)
`)
	writeTestFile(t, filepath.Join(dir, "Sources", "MyLib", "MyLib.swift"), "public let answer = 42\n")
	return dir
}

func swiftTestSet(t *testing.T, provider releaseProvider, owner string, tag string) *packagePublicationSet {
	t.Helper()
	return &packagePublicationSet{
		cfg:          config{packageRegistryOwner: owner, packageRegistryURL: "https://git.example"},
		provider:     provider,
		releaseTag:   parseReleaseTag(tag),
		temporaryDir: t.TempDir(),
	}
}

func TestPreflightSwiftPackage(t *testing.T) {
	dir := writeSwiftTestPackage(t, "MyLib")
	writeTestFile(t, filepath.Join(dir, swiftMetadataFile), `{"description":"A library"}`)
	set := swiftTestSet(t, releaseForgejo, "owner", "packages/my-lib/v1.2.3")
	publication := &packagePublication{kind: packageSwift, dir: dir, manifest: filepath.Join(dir, "Package.swift")}
	if err := publication.preflight(set); err != nil {
		t.Fatal(err)
	}
	if publication.name != "owner.MyLib" || publication.version != "1.2.3" || publication.manifestName != "owner.mylib" {
		t.Fatalf("publication = %q@%q (%q); want owner.MyLib@1.2.3 (owner.mylib)", publication.name, publication.version, publication.manifestName)
	}
	if !slices.Equal(publication.dependencies, []string{"owner.core"}) {
		t.Fatalf("dependencies = %q; want [owner.core]", publication.dependencies)
	}
	if len(publication.artifacts) != 1 {
		t.Fatalf("artifacts = %q; want one archive", publication.artifacts)
	}
	reader, err := zip.OpenReader(publication.artifacts[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	var names []string
	for _, file := range reader.File {
		names = append(names, file.Name)
	}
	for _, want := range []string{"owner.MyLib-1.2.3/Package.swift", "owner.MyLib-1.2.3/Sources/MyLib/MyLib.swift", "owner.MyLib-1.2.3/" + swiftMetadataFile} {
		if !slices.Contains(names, want) {
			t.Errorf("archive entries = %q; want %q", names, want)
		}
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "owner.MyLib-1.2.3/") {
			t.Errorf("archive entry %q is outside the top-level directory", name)
		}
	}
}

func TestPreflightSwiftPackageRejectsInvalidIdentities(t *testing.T) {
	for _, test := range []struct {
		name     string
		provider releaseProvider
		owner    string
		pkg      string
		tag      string
		err      string
	}{
		{name: "owner with underscore", provider: releaseForgejo, owner: "my_org", pkg: "MyLib", tag: "v1.2.3", err: "PACKAGE_REGISTRY_OWNER"},
		{name: "name with dot", provider: releaseForgejo, owner: "owner", pkg: "My.Lib", tag: "v1.2.3", err: "not a valid registry name"},
		{name: "forgejo prerelease", provider: releaseForgejo, owner: "owner", pkg: "MyLib", tag: "v1.2.3-rc.1", err: "Forgejo would drop"},
		{name: "loose version", provider: releaseGitea, owner: "owner", pkg: "MyLib", tag: "v1.2", err: "strict semantic version"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := writeSwiftTestPackage(t, test.pkg)
			publication := &packagePublication{kind: packageSwift, dir: dir, manifest: filepath.Join(dir, "Package.swift")}
			err := publication.preflight(swiftTestSet(t, test.provider, test.owner, test.tag))
			if err == nil || !strings.Contains(err.Error(), test.err) {
				t.Fatalf("preflight() = %v; want error containing %q", err, test.err)
			}
		})
	}
}

func TestPreflightSwiftPackageAllowsGiteaPrerelease(t *testing.T) {
	dir := writeSwiftTestPackage(t, "MyLib")
	publication := &packagePublication{kind: packageSwift, dir: dir, manifest: filepath.Join(dir, "Package.swift")}
	if err := publication.preflight(swiftTestSet(t, releaseGitea, "owner", "v1.2.3-rc.1")); err != nil {
		t.Fatal(err)
	}
	if publication.version != "1.2.3-rc.1" {
		t.Fatalf("version = %q; want 1.2.3-rc.1", publication.version)
	}
}

func TestPublishSwiftPackageUploadsArchiveAndMetadata(t *testing.T) {
	type part struct{ contentType, body string }
	var method, path, accept, authorization string
	parts := map[string]part{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		method, path = request.Method, request.URL.Path
		accept, authorization = request.Header.Get("Accept"), request.Header.Get("Authorization")
		_, params, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
		if err != nil {
			t.Errorf("content type: %v", err)
			return
		}
		reader := multipart.NewReader(request.Body, params["boundary"])
		for {
			next, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Errorf("reading part: %v", err)
				return
			}
			body, _ := io.ReadAll(next)
			parts[next.FormName()] = part{next.Header.Get("Content-Type"), string(body)}
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, swiftMetadataFile), `{"description":"A library"}`)
	archive := filepath.Join(t.TempDir(), "archive.zip")
	writeTestFile(t, archive, "zip")
	set := &packagePublicationSet{
		cfg:      config{packageRegistryOwner: "llc", packageRegistryURL: server.URL, packageRegistryToken: "secret"},
		provider: releaseForgejo,
	}
	publication := &packagePublication{kind: packageSwift, name: "llc.MyLib", version: "1.2.3", dir: dir, artifacts: []string{archive}}
	if err := publication.publish(set); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPut || path != "/api/packages/llc/swift/llc/MyLib/1.2.3" {
		t.Fatalf("request = %s %s", method, path)
	}
	if accept != swiftRegistryAccept || authorization != "token secret" {
		t.Fatalf("accept = %q, authorization = %q", accept, authorization)
	}
	if got := parts["source-archive"]; got != (part{"application/zip", "zip"}) {
		t.Fatalf("source-archive = %#v", got)
	}
	if got := parts["metadata"]; got != (part{"application/json", `{"description":"A library"}`}) {
		t.Fatalf("metadata = %#v", got)
	}
}

func TestPackageTokenDiscoversSwiftOnlyOnForgejoAndGitea(t *testing.T) {
	for _, provider := range []releaseProvider{releaseForgejo, releaseGitea, releaseGitHub} {
		t.Run(string(provider), func(t *testing.T) {
			set, err := discoverPackagesForTest(t, config{packageRegistryToken: "token"}, provider, writeSwiftTestPackage(t, "MyLib"))
			if err != nil {
				t.Fatal(err)
			}
			if provider == releaseGitHub {
				if set != nil {
					t.Fatalf("GitHub discovered Swift packages: %#v", set.packages)
				}
				return
			}
			if set == nil || len(set.packages) != 1 || set.packages[0].kind != packageSwift || set.packages[0].name != "owner.MyLib" {
				t.Fatalf("prepared packages = %#v; want owner.MyLib", set)
			}
		})
	}
}
