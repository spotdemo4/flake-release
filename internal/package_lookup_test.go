package flakerelease

import (
	"archive/zip"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// registryServer is a fake registry that serves bodies by request URI and records each
// request with its Authorization header.
type registryServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
}

func (server *registryServer) recorded() []string {
	server.mu.Lock()
	defer server.mu.Unlock()
	return slices.Clone(server.requests)
}

// useRegistryServer serves each body in bodies at its request URI, and 404 otherwise.
func useRegistryServer(t *testing.T, bodies map[string]string) *registryServer {
	t.Helper()
	recorder := &registryServer{}
	recorder.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.mu.Lock()
		recorder.requests = append(recorder.requests, strings.TrimSpace(r.URL.RequestURI()+" "+r.Header.Get("Authorization")))
		recorder.mu.Unlock()
		body, ok := bodies[r.URL.RequestURI()]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if strings.HasPrefix(body, "status:") {
			code := map[string]int{"status:401": http.StatusUnauthorized, "status:500": http.StatusInternalServerError}[body]
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"message":"lookup failed"}`))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(recorder.Close)
	return recorder
}

// hostLookupSet is a Forgejo package publication set whose registry is server.
func hostLookupSet(server *registryServer, publication packagePublication) *packagePublicationSet {
	return &packagePublicationSet{
		cfg: config{
			packageRegistryOwner:    "owner",
			packageRegistryURL:      server.URL,
			packageRegistryToken:    "registry-token",
			packageRegistryUsername: "user",
		},
		provider: releaseForgejo,
		packages: []packagePublication{publication},
	}
}

func basicAuth(username string, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
}

func TestCargoIndexPath(t *testing.T) {
	for name, want := range map[string]string{
		"a":     "1/a",
		"ab":    "2/ab",
		"abc":   "3/a/abc",
		"Serde": "se/rd/serde",
	} {
		if got := cargoIndexPath(name); got != want {
			t.Errorf("cargoIndexPath(%q) = %q; want %q", name, got, want)
		}
	}
}

func TestLookupFindsVersionsInEachRegistry(t *testing.T) {
	server := useRegistryServer(t, map[string]string{
		"/api/packages/owner/cargo/ex/am/example":                                  "{\"name\":\"example\",\"vers\":\"1.2.2\"}\n{\"name\":\"example\",\"vers\":\"1.2.3+build.1\"}\n",
		"/api/packages/owner/npm/@scope%2Fexample":                                 `{"versions":{"1.2.3":{}}}`,
		"/api/packages/owner/go/example.com/!repo/@v/v1.2.3.info":                  `{"Version":"v1.2.3"}`,
		"/api/packages/owner/maven/com/example/app/1.2.3/app-1.2.3.pom":            "<project/>",
		"/api/packages/owner/pypi/simple/my-project":                               `<a href="/files/my-project-1.2.3.tar.gz#sha256=1">my_project-1.2.3.tar.gz</a><br>`,
		"/api/packages/owner/swift/owner/MyLib/1.2.3":                              `{"id":"owner.MyLib","version":"1.2.3"}`,
		"/api/v1/publisher/published?name=app&namespace=com.example&version=1.2.3": `{"published":true}`,
	})
	previous := mavenCentralURL
	mavenCentralURL = server.URL
	t.Cleanup(func() { mavenCentralURL = previous })

	for _, test := range []struct {
		publication packagePublication
		auth        string
	}{
		{packagePublication{kind: packageCargo, name: "example", version: "1.2.3"}, "Bearer registry-token"},
		{packagePublication{kind: packageNPM, name: "@scope/example", version: "1.2.3"}, "Bearer registry-token"},
		{packagePublication{kind: packageGo, name: "example.com/Repo", version: "v1.2.3"}, "token registry-token"},
		{packagePublication{kind: packageMaven, name: "com.example:app", version: "1.2.3"}, basicAuth("user", "registry-token")},
		{packagePublication{kind: packagePyPI, name: "My.Project", version: "1.2.3", artifacts: []string{"/tmp/dist/my_project-1.2.3.tar.gz"}}, basicAuth("user", "registry-token")},
		{packagePublication{kind: packageSwift, name: "owner.MyLib", version: "1.2.3"}, "token registry-token"},
		{packagePublication{kind: packageMaven, registry: registryMavenCentral, name: "com.example:app", version: "1.2.3"}, "Bearer " + base64.StdEncoding.EncodeToString([]byte("central-user:central-token"))},
	} {
		t.Run(string(test.publication.registry)+"/"+string(test.publication.kind), func(t *testing.T) {
			set := hostLookupSet(server, test.publication)
			set.cfg.mavenCentralUsername, set.cfg.mavenCentralToken = "central-user", "central-token"
			before := len(server.recorded())
			existing, err := test.publication.lookup(set)
			if err != nil {
				t.Fatal(err)
			}
			if !existing.served {
				t.Fatalf("lookup() = %#v; want served", existing)
			}
			requests := server.recorded()[before:]
			if len(requests) != 1 || !strings.HasSuffix(requests[0], " "+test.auth) {
				t.Fatalf("requests = %q; want one with %q", requests, test.auth)
			}

			missing := test.publication
			missing.version = "9.9.9"
			missing.artifacts = []string{"/tmp/dist/my_project-9.9.9.tar.gz"}
			if existing, err := missing.lookup(set); err != nil || existing.served || existing.remaining != nil {
				t.Fatalf("lookup() of another version = %#v, %v; want not served", existing, err)
			}
		})
	}
}

func TestLookupFindsVersionsInPublicRegistries(t *testing.T) {
	server := useRegistryServer(t, map[string]string{
		"/ex/am/example":        `{"name":"example","vers":"1.2.3"}`,
		"/@scope%2Fexample":     `{"versions":{"1.2.3":{}}}`,
		"/my-project":           `<a href="https://files/1">my_project-1.2.3-py3-none-any.whl</a>`,
		"/example.com/m@v1.2.3": "<html></html>",
	})
	previous := []string{cratesIOIndexURL, npmjsRegistryURL, pyPISimpleURL, pkgGoDevURL}
	cratesIOIndexURL, npmjsRegistryURL, pyPISimpleURL, pkgGoDevURL = server.URL+"/", server.URL+"/", server.URL+"/", server.URL
	t.Cleanup(func() {
		cratesIOIndexURL, npmjsRegistryURL, pyPISimpleURL, pkgGoDevURL = previous[0], previous[1], previous[2], previous[3]
	})

	set := &packagePublicationSet{cfg: config{npmjsToken: "npm-token"}}
	for _, publication := range []packagePublication{
		{kind: packageCargo, registry: registryCratesIO, name: "example", version: "1.2.3"},
		{kind: packageNPM, registry: registryNPMJS, name: "@scope/example", version: "1.2.3"},
		{kind: packagePyPI, registry: registryPyPI, name: "my_project", version: "1.2.3", artifacts: []string{"dist/my_project-1.2.3-py3-none-any.whl"}},
		{kind: packageGo, registry: registryPkgGoDev, name: "example.com/m", version: "v1.2.3"},
	} {
		existing, err := publication.lookup(set)
		if err != nil || !existing.served {
			t.Fatalf("%s lookup() = %#v, %v; want served", publication.registry, existing, err)
		}
	}
	if requests := server.recorded(); !slices.Contains(requests, "/@scope%2Fexample Bearer npm-token") || !slices.Contains(requests, "/ex/am/example") {
		t.Fatalf("requests = %q; want npmjs.com with its token and crates.io without one", requests)
	}
}

func TestLookupPyPIReportsRemainingDistributions(t *testing.T) {
	server := useRegistryServer(t, map[string]string{
		"/api/packages/owner/pypi/simple/example": `<a href="/1">example-1.2.3.tar.gz</a><br><a href="/2">example-1.2.2-py3-none-any.whl</a>`,
	})
	sdist, wheel := filepath.Join("dist", "example-1.2.3.tar.gz"), filepath.Join("dist", "example-1.2.3-py3-none-any.whl")
	publication := packagePublication{kind: packagePyPI, name: "example", version: "1.2.3", artifacts: []string{sdist, wheel}}
	set := hostLookupSet(server, publication)
	if err := set.checkRegistries(); err != nil {
		t.Fatal(err)
	}
	if got := set.packages[0]; got.served || !slices.Equal(got.artifacts, []string{wheel}) {
		t.Fatalf("publication = served %t with artifacts %q; want only the wheel left to upload", got.served, got.artifacts)
	}
}

func TestCheckRegistryWarnsWhenLookupFails(t *testing.T) {
	output := captureHumanOutput(t)
	server := useRegistryServer(t, map[string]string{"/api/packages/owner/npm/example": "status:500"})
	set := hostLookupSet(server, packagePublication{kind: packageNPM, name: "example", version: "1.2.3"})
	if err := set.checkRegistries(); err != nil {
		t.Fatal(err)
	}
	if publication := set.packages[0]; !publication.checked || publication.served {
		t.Fatalf("publication = %#v; want checked and published", publication)
	}
	if want := "warning: can't check whether Forgejo already has it, so it is published: GET " + server.URL + "/api/packages/owner/npm/example failed: 500 Internal Server Error: lookup failed"; !strings.Contains(output.String(), want) {
		t.Fatalf("output = %q; want %q", output.String(), want)
	}
}

// gradleLookupSet is a Forgejo and Maven Central publication set for a Gradle build
// whose subprojects publish runtime and compiler, counting the builds that list them.
func gradleLookupSet(t *testing.T, server *registryServer, listings *int) *packagePublicationSet {
	t.Helper()
	previous := mavenCentralURL
	mavenCentralURL = server.URL
	t.Cleanup(func() { mavenCentralURL = previous })
	publication := packagePublication{kind: packageGradle, source: "/src", dir: t.TempDir(), name: "com.example:app", version: "1.2.3"}
	central := publication
	central.registry = registryMavenCentral
	set := hostLookupSet(server, publication)
	set.packages = append(set.packages, central)
	set.temporaryDir = t.TempDir()
	set.cfg.mavenCentralUsername, set.cfg.mavenCentralToken = "central-user", "central-token"
	set.commands = fakePackageCommandRunner{
		requireFunc: func(string) error { return nil },
		captureFunc: func(options commandOptions) (string, error) {
			*listings++
			if options.name != "gradle" || !slices.Contains(options.args, gradlePublicationsTask) || options.dir != publication.dir {
				t.Fatalf("listing command = %q %q in %s", options.name, options.args, options.dir)
			}
			return "Configuration on demand is an incubating feature.\n" +
				gradlePublicationPrefix + "com.example:app-runtime:1.2.3 :runtime:publishMavenPublicationToFlakeReleaseRepository\n" +
				gradlePublicationPrefix + "com.example:app-compiler:1.2.3 :compiler:publishMavenPublicationToFlakeReleaseRepository\n", nil
		},
	}
	return set
}

func TestLookupGradleFindsEveryPublication(t *testing.T) {
	server := useRegistryServer(t, map[string]string{
		"/api/packages/owner/maven/com/example/app-runtime/1.2.3/app-runtime-1.2.3.pom":     "<project/>",
		"/api/packages/owner/maven/com/example/app-compiler/1.2.3/app-compiler-1.2.3.pom":   "<project/>",
		"/api/v1/publisher/published?name=app-runtime&namespace=com.example&version=1.2.3":  `{"published":true}`,
		"/api/v1/publisher/published?name=app-compiler&namespace=com.example&version=1.2.3": `{"published":true}`,
	})
	listings := 0
	set := gradleLookupSet(t, server, &listings)
	if err := set.checkRegistries(); err != nil {
		t.Fatal(err)
	}
	for _, publication := range set.packages {
		if !publication.served {
			t.Fatalf("%s publication was not found", packageRegistryName(publication.registry, set.provider))
		}
	}
	if listings != 1 {
		t.Fatalf("gradle listed the publications %d times; want once for both registries", listings)
	}
	if requests := server.recorded(); len(requests) != 4 {
		t.Fatalf("requests = %q; want each publication looked up on each registry", requests)
	}
}

func TestLookupGradleNeedsEveryPublication(t *testing.T) {
	output := captureHumanOutput(t)
	server := useRegistryServer(t, map[string]string{
		"/api/packages/owner/maven/com/example/app-runtime/1.2.3/app-runtime-1.2.3.pom":    "<project/>",
		"/api/v1/publisher/published?name=app-runtime&namespace=com.example&version=1.2.3": `{"published":true}`,
	})
	listings := 0
	set := gradleLookupSet(t, server, &listings)
	if err := set.checkRegistries(); err != nil {
		t.Fatal(err)
	}
	for _, publication := range set.packages {
		if publication.served {
			t.Fatalf("%s publication was found without app-compiler", packageRegistryName(publication.registry, set.provider))
		}
	}
	if host, want := set.packages[0], []string{":compiler:publishMavenPublicationToFlakeReleaseRepository"}; !slices.Equal(host.publishTasks, want) {
		t.Fatalf("Forgejo publish tasks = %q; want %q", host.publishTasks, want)
	}
	// What Maven Central lacks of the version is only known once it is built.
	if central := set.packages[1]; !central.partlyServed || len(central.publishTasks) != 0 {
		t.Fatalf("Maven Central publication = partly served %t with publish tasks %q; want it partly served without any", central.partlyServed, central.publishTasks)
	}
	for _, want := range []string{
		"Forgejo has only some of its publications, so only the missing ones are published: com.example:app-compiler:1.2.3",
		"only some of its publications are there; missing com.example:app-compiler:1.2.3",
	} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("output = %q; want %q", output.String(), want)
		}
	}
}

func TestLookupGradlePublishesEveryPublicationWhenNoneArePublished(t *testing.T) {
	server := useRegistryServer(t, nil)
	listings := 0
	set := gradleLookupSet(t, server, &listings)
	if err := set.checkRegistries(); err != nil {
		t.Fatal(err)
	}
	for _, publication := range set.packages {
		if publication.served || len(publication.publishTasks) != 0 {
			t.Fatalf("%s publication = served %t with publish tasks %q; want every publication published", packageRegistryName(publication.registry, set.provider), publication.served, publication.publishTasks)
		}
	}
}

func TestPartiallyPublishedGradleVersionPublishesOnlyTheMissingPublications(t *testing.T) {
	server := useRegistryServer(t, map[string]string{
		"/api/packages/owner/maven/com/example/app-runtime/1.2.3/app-runtime-1.2.3.pom": "<project/>",
	})
	listings := 0
	set := gradleLookupSet(t, server, &listings)
	set.packages = set.packages[:1]
	set.releaseTag = parseReleaseTag("v1.2.3")
	if err := set.checkRegistries(); err != nil {
		t.Fatal(err)
	}
	var commands []commandOptions
	set.commands = fakePackageCommandRunner{
		requireFunc: func(string) error { return nil },
		runFunc: func(options commandOptions) error {
			commands = append(commands, options)
			return nil
		},
	}
	if err := set.publish(); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 1 {
		t.Fatalf("commands = %v; want one publish", commands)
	}
	args := commands[0].args
	if !slices.Contains(args, ":compiler:publishMavenPublicationToFlakeReleaseRepository") || slices.Contains(args, ":runtime:publishMavenPublicationToFlakeReleaseRepository") || slices.Contains(args, "publishAllPublicationsToFlakeReleaseRepository") {
		t.Fatalf("publish args = %q; want only app-compiler's publish task", args)
	}
	if !set.packages[0].published {
		t.Fatal("publication was not marked published")
	}
}

// A project of a multi-project build may keep its publication out of a build that starts at
// the root, such as one that is released on its own. Gradle lists the publication there all the
// same, so only the build shows which ones the version has on Maven Central.
func TestPartlyPublishedMavenCentralVersionUploadsOnlyWhatIsMissing(t *testing.T) {
	const published = `{"published":true}`
	key, _ := testSigningKey(t, "")
	for _, test := range []struct {
		name  string
		built []string
		want  []string
	}{
		{name: "nothing is missing", built: []string{"app-runtime"}},
		{name: "a publication is missing", built: []string{"app-runtime", "app-compiler"}, want: []string{"app-compiler"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := useRegistryServer(t, map[string]string{
				"/api/v1/publisher/published?name=app-runtime&namespace=com.example&version=1.2.3": published,
			})
			listings := 0
			set := gradleLookupSet(t, server, &listings)
			set.packages = set.packages[1:]
			set.releaseTag = parseReleaseTag("v1.2.3")
			set.cfg.mavenCentralSigningKey = key
			listing := set.commands.(fakePackageCommandRunner)
			listing.runFunc = func(options commandOptions) error {
				repository := filepath.Join(filepath.Dir(options.args[1]), "repository")
				for _, artifact := range test.built {
					writeCentralTestArtifact(t, repository, artifact, centralTestPom, "sources", "javadoc")
				}
				return nil
			}
			set.commands = listing
			ready := preparedRelease{releaseGroup: releaseGroup{tag: set.releaseTag}, publications: set}
			if node := planPublication(set.cfg, set.provider, ready, set.packages[0]); node.note != "partly published" {
				t.Fatalf("planPublication() = %#v; want it partly published", node)
			}
			if err := set.checkRegistries(); err != nil {
				t.Fatal(err)
			}
			if err := set.verify(nil); err != nil {
				t.Fatal(err)
			}
			publication := set.packages[0]
			if publication.served != (len(test.want) == 0) {
				t.Fatalf("served = %t; want it only when nothing is missing", publication.served)
			}
			var artifacts []string
			for _, bundle := range publication.artifacts {
				archive, err := zip.OpenReader(bundle)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = archive.Close() }()
				for _, file := range archive.File {
					artifact := strings.Split(file.Name, "/")[2]
					if !slices.Contains(artifacts, artifact) {
						artifacts = append(artifacts, artifact)
					}
				}
			}
			if !slices.Equal(artifacts, test.want) {
				t.Fatalf("bundled artifacts = %q; want %q", artifacts, test.want)
			}
		})
	}
}

func TestLookupGradleWarnsOnceWhenListingFails(t *testing.T) {
	for _, test := range []struct {
		name    string
		capture func(commandOptions) (string, error)
		warning string
	}{
		{
			name:    "gradle fails",
			capture: func(commandOptions) (string, error) { return "", errors.New("exit status 1") },
			warning: "so it is published: listing gradle publications: exit status 1",
		},
		{
			name:    "no publications",
			capture: func(commandOptions) (string, error) { return "BUILD SUCCESSFUL\n", nil },
			warning: "so it is published: gradle build has no Maven publications",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := captureHumanOutput(t)
			server := useRegistryServer(t, nil)
			listings := 0
			set := gradleLookupSet(t, server, &listings)
			set.commands = fakePackageCommandRunner{
				requireFunc: func(string) error { return nil },
				captureFunc: func(options commandOptions) (string, error) {
					listings++
					if !slices.Contains(options.secrets, "registry-token") || !slices.Contains(options.secrets, "central-token") {
						t.Errorf("listing secrets = %q; want both registry tokens redacted", options.secrets)
					}
					return test.capture(options)
				},
			}
			if err := set.checkRegistries(); err != nil {
				t.Fatal(err)
			}
			for _, publication := range set.packages {
				registry := packageRegistryName(publication.registry, set.provider)
				if publication.served {
					t.Fatalf("%s publication was found without a listing", registry)
				}
				if want := "can't check whether " + registry + " already has it, " + test.warning; !strings.Contains(output.String(), want) {
					t.Fatalf("output = %q; want %q", output.String(), want)
				}
			}
			if listings != 1 {
				t.Fatalf("gradle listed the publications %d times; want once for both registries", listings)
			}
			if requests := server.recorded(); len(requests) != 0 {
				t.Fatalf("requests = %q; want none", requests)
			}
		})
	}
}

func TestParseGradlePublications(t *testing.T) {
	core := gradlePublicationPrefix + "com.example:core:1.2.3 :core:publishMavenPublicationToFlakeReleaseRepository\n"
	publications, err := parseGradlePublications(core + core + "noise\n" + gradlePublicationPrefix + "com.example:bom:1.2.3 :publishBomPublicationToFlakeReleaseRepository\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []gradlePublication{
		{mavenCoordinates{"com.example", "core", "1.2.3"}, ":core:publishMavenPublicationToFlakeReleaseRepository"},
		{mavenCoordinates{"com.example", "bom", "1.2.3"}, ":publishBomPublicationToFlakeReleaseRepository"},
	}
	if !slices.Equal(publications, want) {
		t.Fatalf("publications = %#v; want %#v", publications, want)
	}
	for _, line := range []string{
		"com.example:core:null :core:publishMavenPublicationToFlakeReleaseRepository",
		"com.example:core:1.2.3",
		"com.example:core:1.2.3 publishMavenPublicationToFlakeReleaseRepository",
	} {
		if _, err := parseGradlePublications(gradlePublicationPrefix + line + "\n"); err == nil {
			t.Fatalf("publication %q was accepted", line)
		}
	}
}

func TestLookupMavenCentralNeedsCredentials(t *testing.T) {
	_, err := lookupMavenCentral("", "", "com.example:app", "1.2.3")
	if err == nil || !strings.Contains(err.Error(), "MAVEN_CENTRAL_USERNAME") {
		t.Fatalf("error = %v; want missing credentials", err)
	}
}

func TestAlreadyPublishedVersionIsNotVerifiedOrPublished(t *testing.T) {
	output := captureHumanOutput(t)
	server := useRegistryServer(t, map[string]string{"/api/packages/owner/npm/example": `{"versions":{"1.2.3":{}}}`})
	var commands []commandOptions
	set := hostLookupSet(server, packagePublication{kind: packageNPM, name: "example", manifestName: "example", version: "1.2.3"})
	set.releaseTag = parseReleaseTag("v1.2.3")
	set.commands = fakePackageCommandRunner{
		requireFunc: func(string) error { return nil },
		runFunc: func(options commandOptions) error {
			commands = append(commands, options)
			return nil
		},
	}
	if err := set.checkRegistries(); err != nil {
		t.Fatal(err)
	}
	if err := set.verify(nil); err != nil {
		t.Fatal(err)
	}
	if err := set.publish(); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 0 {
		t.Fatalf("commands = %v; want no dry run or publish", commands)
	}
	for _, text := range []string{"Forgejo already has it, so it is not published again", "Forgejo already has it; skipping verification", "already published; skipping publish"} {
		if !strings.Contains(output.String(), text) {
			t.Fatalf("output = %q; want %q", output.String(), text)
		}
	}
	if links := set.releaseLinks(); len(links) != 1 {
		t.Fatalf("links = %#v; want the version already published", links)
	}
}

func TestParseStagedTimeout(t *testing.T) {
	for value, want := range map[string]string{"": "0s", "0": "0s", "30m": "30m0s", " 1h ": "1h0m0s"} {
		got, err := parseStagedTimeout(value)
		if err != nil || got.String() != want {
			t.Errorf("parseStagedTimeout(%q) = %v, %v; want %s", value, got, err, want)
		}
	}
	for _, value := range []string{"30", "-1m", "soon"} {
		if _, err := parseStagedTimeout(value); err == nil || !strings.Contains(err.Error(), "HEXPM_STAGED_TIMEOUT") {
			t.Errorf("parseStagedTimeout(%q) error = %v; want invalid", value, err)
		}
	}
}
