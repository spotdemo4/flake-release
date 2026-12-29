package flakerelease

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// packageLinkServer is a Forgejo package API that, like Forgejo, refuses to link a
// package that is already linked.
type packageLinkServer struct {
	*httptest.Server
	mu sync.Mutex
	// linked maps the path of each package to its repository, which is empty without one.
	linked map[string]string
	// onLink runs before a link request is answered.
	onLink func(path string)
	// forbidden refuses every link.
	forbidden bool
	links     []string
}

func newPackageLinkServer(t *testing.T, linked map[string]string) *packageLinkServer {
	t.Helper()
	server := &packageLinkServer{linked: linked}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.mu.Lock()
		defer server.mu.Unlock()
		if r.Header.Get("Authorization") != "token registry-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path := strings.TrimPrefix(r.URL.EscapedPath(), "/api/v1/packages/")
		if r.Method == http.MethodPost {
			pkg, repo, _ := strings.Cut(path, "/-/link/")
			if server.onLink != nil {
				server.onLink(pkg)
			}
			current, ok := server.linked[pkg]
			switch {
			case !ok:
				w.WriteHeader(http.StatusNotFound)
			case server.forbidden:
				w.WriteHeader(http.StatusForbidden)
			case current != "":
				w.WriteHeader(http.StatusBadRequest)
			default:
				server.linked[pkg] = "owner/" + repo
				server.links = append(server.links, pkg)
				w.WriteHeader(http.StatusCreated)
			}
			return
		}
		pkg, version := path[:strings.LastIndex(path, "/")], path[strings.LastIndex(path, "/")+1:]
		repo, ok := server.linked[pkg]
		if !ok || strings.TrimPrefix(version, "v") != "1.2.3" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if repo == "" {
			_, _ = io.WriteString(w, `{"repository":null}`)
			return
		}
		_, _ = io.WriteString(w, `{"repository":{"full_name":"`+repo+`"}}`)
	}))
	t.Cleanup(server.Close)
	return server
}

func (server *packageLinkServer) set(provider releaseProvider) *packagePublicationSet {
	return &packagePublicationSet{
		cfg: config{
			gitRepository:        "owner/repo",
			gitServerURL:         server.URL,
			packageRegistryOwner: "owner",
			packageRegistryURL:   server.URL + "/",
			packageRegistryToken: "registry-token",
		},
		provider: provider,
	}
}

func TestLinkRepositoryLinksEachKind(t *testing.T) {
	for _, test := range []struct {
		publication packagePublication
		want        string
	}{
		{packagePublication{kind: packageCargo, name: "example", version: "1.2.3"}, "owner/cargo/example"},
		{packagePublication{kind: packageGo, name: "example.com/repo", version: "v1.2.3"}, "owner/go/example.com%2Frepo"},
		{packagePublication{kind: packageNPM, name: "@scope/example", version: "1.2.3"}, "owner/npm/@scope%2Fexample"},
		{packagePublication{kind: packagePyPI, name: "My_Project", version: "1.2.3"}, "owner/pypi/my-project"},
		{packagePublication{kind: packageMaven, name: "com.example:app", version: "1.2.3"}, "owner/maven/com.example:app"},
		{packagePublication{kind: packageSwift, name: "owner.MyLib", version: "1.2.3"}, "owner/swift/owner.MyLib"},
		{packagePublication{kind: packageNuGet, name: "Example", version: "1.2.3+build"}, "owner/nuget/Example"},
	} {
		for _, provider := range []releaseProvider{releaseForgejo, releaseGitea} {
			t.Run(string(provider)+"/"+string(test.publication.kind), func(t *testing.T) {
				output := captureHumanOutput(t)
				server := newPackageLinkServer(t, map[string]string{test.want: ""})
				server.set(provider).linkRepository(&test.publication)
				if !slices.Equal(server.links, []string{test.want}) {
					t.Fatalf("linked %q; want %q; output = %q", server.links, test.want, output.String())
				}
			})
		}
	}
}

func TestLinkRepositoryLinksEveryGradlePublication(t *testing.T) {
	server := newPackageLinkServer(t, map[string]string{"owner/maven/com.example:core": "", "owner/maven/com.example:runtime": ""})
	set := server.set(releaseForgejo)
	set.gradlePublications = map[string]gradlePublicationListing{"/source": {publications: []gradlePublication{
		{coordinates: mavenCoordinates{"com.example", "core", "1.2.3"}},
		{coordinates: mavenCoordinates{"com.example", "runtime", "1.2.3"}},
	}}}
	set.linkRepository(&packagePublication{kind: packageGradle, source: "/source", name: "com.example:root", version: "1.2.3"})
	if want := []string{"owner/maven/com.example:core", "owner/maven/com.example:runtime"}; !slices.Equal(server.links, want) {
		t.Fatalf("linked %q; want %q", server.links, want)
	}
}

func TestLinkRepositoryLinksNuGetRuntimePackages(t *testing.T) {
	server := newPackageLinkServer(t, map[string]string{"owner/nuget/Tool": "", "owner/nuget/Tool.linux-x64": ""})
	dir := t.TempDir()
	var artifacts []string
	for _, id := range []string{"Tool.linux-x64", "Tool"} {
		path := filepath.Join(dir, id+".1.2.3.nupkg")
		writeTestNuGetPackage(t, path, id, "1.2.3", "")
		artifacts = append(artifacts, path)
	}
	server.set(releaseForgejo).linkRepository(&packagePublication{kind: packageNuGet, name: "Tool", version: "1.2.3", artifacts: artifacts})
	if want := []string{"owner/nuget/Tool.linux-x64", "owner/nuget/Tool"}; !slices.Equal(server.links, want) {
		t.Fatalf("linked %q; want %q", server.links, want)
	}
}

func TestLinkRepositoryOutcomes(t *testing.T) {
	const path = "owner/cargo/example"
	for _, test := range []struct {
		name      string
		linked    map[string]string
		configure func(*packageLinkServer, *packagePublicationSet, *packagePublication)
		want      string
		warns     bool
	}{
		{name: "already linked", linked: map[string]string{path: "owner/repo"}, want: "example is already linked to owner/repo"},
		{name: "linked elsewhere", linked: map[string]string{path: "owner/other"}, want: "example is already linked to owner/other"},
		{
			name:   "linked by another runner",
			linked: map[string]string{path: ""},
			configure: func(server *packageLinkServer, _ *packagePublicationSet, _ *packagePublication) {
				server.onLink = func(pkg string) { server.linked[pkg] = "owner/repo" }
			},
			want: "example is already linked to owner/repo",
		},
		{
			name:   "forbidden",
			linked: map[string]string{path: ""},
			configure: func(server *packageLinkServer, _ *packagePublicationSet, _ *packagePublication) {
				server.forbidden = true
			},
			want:  "403 Forbidden",
			warns: true,
		},
		{name: "not listed", want: "the registry's API does not list it", warns: true},
		{
			name:   "another owner",
			linked: map[string]string{path: ""},
			configure: func(_ *packageLinkServer, set *packagePublicationSet, _ *packagePublication) {
				set.cfg.gitRepository = "someone/repo"
			},
			want: "not linking it to someone/repo",
		},
		{
			name:   "another server",
			linked: map[string]string{path: ""},
			configure: func(_ *packageLinkServer, set *packagePublicationSet, _ *packagePublication) {
				set.cfg.gitServerURL = "https://git.example"
			},
			want: "not linking it to owner/repo",
		},
		{
			name:   "public registry",
			linked: map[string]string{path: ""},
			configure: func(_ *packageLinkServer, _ *packagePublicationSet, publication *packagePublication) {
				publication.registry = registryCratesIO
			},
		},
		{
			name:   "github",
			linked: map[string]string{path: ""},
			configure: func(_ *packageLinkServer, set *packagePublicationSet, _ *packagePublication) {
				set.provider = releaseGitHub
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := captureHumanOutput(t)
			server := newPackageLinkServer(t, test.linked)
			set := server.set(releaseForgejo)
			publication := packagePublication{kind: packageCargo, name: "example", version: "1.2.3"}
			if test.configure != nil {
				test.configure(server, set, &publication)
			}
			set.linkRepository(&publication)
			if len(server.links) != 0 {
				t.Fatalf("linked %q; want none", server.links)
			}
			got := output.String()
			if !strings.Contains(got, test.want) || (test.want == "" && got != "") || strings.Contains(got, "warning: ") != test.warns {
				t.Fatalf("output = %q; want %q with warning %t", got, test.want, test.warns)
			}
		})
	}
}

func TestDryRunDoesNotLinkAlreadyPublishedPackages(t *testing.T) {
	output := captureHumanOutput(t)
	server := newPackageLinkServer(t, map[string]string{"owner/npm/example": ""})
	set := server.set(releaseForgejo)
	set.cfg.dryRun = true
	set.packages = []packagePublication{{kind: packageNPM, name: "example", version: "1.2.3", checked: true, served: true}}
	if err := set.publish(); err != nil {
		t.Fatal(err)
	}
	if len(server.links) != 0 {
		t.Fatalf("linked %q; want none", server.links)
	}
	if want := "dry run: skipping linking it to owner/repo"; !strings.Contains(output.String(), want) {
		t.Fatalf("output = %q; want %q", output.String(), want)
	}
}

func TestPublishLinksRuntimesOfAlreadyPublishedToolProject(t *testing.T) {
	output := captureHumanOutput(t)
	// The registry has no package for osx-arm64.
	server := newPackageLinkServer(t, map[string]string{"owner/nuget/Tool": "", "owner/nuget/Tool.linux-x64": "", "owner/nuget/Tool.win-x64": ""})
	dir := t.TempDir()
	manifest := filepath.Join(dir, "Tool.csproj")
	writeTestFile(t, manifest, "<Project/>")
	set := server.set(releaseForgejo)
	set.releaseTag = parseReleaseTag("v1.2.3")
	set.temporaryDir = t.TempDir()
	set.commands = fakePackageCommandRunner{
		requireFunc: func(string) error { return nil },
		captureFunc: func(commandOptions) (string, error) {
			return `{"Properties":{"PackageId":"Tool","PackageVersion":"1.2.3","IsPackable":"true","PackAsTool":"true","ToolPackageRuntimeIdentifiers":"linux-x64;win-x64; osx-arm64;","RuntimeIdentifiers":"linux-arm64"},"Items":{}}`, nil
		},
		runFunc: func(options commandOptions) error {
			t.Errorf("ran %q; want no command", options.args)
			return nil
		},
	}
	set.packages = []packagePublication{{kind: packageNuGet, dir: dir, manifest: manifest}}
	if err := set.preflight(); err != nil {
		t.Fatal(err)
	}
	set.packages[0].checked, set.packages[0].served = true, true
	if err := set.verify(nil); err != nil {
		t.Fatal(err)
	}
	if err := set.publish(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"owner/nuget/Tool.linux-x64", "owner/nuget/Tool.win-x64", "owner/nuget/Tool"}; !slices.Equal(server.links, want) {
		t.Fatalf("linked %q; want %q", server.links, want)
	}
	if strings.Contains(output.String(), "warning: ") {
		t.Fatalf("output = %q; want no warning", output.String())
	}
}

func TestNuGetToolRuntimeNames(t *testing.T) {
	for _, test := range []struct {
		name       string
		properties string
		want       []string
	}{
		{"tool runtimes", `{"PackAsTool":"true","ToolPackageRuntimeIdentifiers":"any","RuntimeIdentifiers":"linux-x64"}`, []string{"Tool.any"}},
		{"runtimes", `{"PackAsTool":"True","RuntimeIdentifiers":"linux-x64;win-x64"}`, []string{"Tool.linux-x64", "Tool.win-x64"}},
		{"no runtimes", `{"PackAsTool":"true"}`, nil},
		{"not a tool", `{"RuntimeIdentifiers":"linux-x64"}`, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			var evaluation nuGetEvaluation
			if err := json.Unmarshal([]byte(`{"Properties":`+test.properties+`}`), &evaluation); err != nil {
				t.Fatal(err)
			}
			if got := nuGetToolRuntimeNames("Tool", []nuGetEvaluation{evaluation, evaluation}); !slices.Equal(got, test.want) {
				t.Fatalf("nuGetToolRuntimeNames() = %q; want %q", got, test.want)
			}
		})
	}
}

func TestPublishLinksNewAndAlreadyPublishedPackages(t *testing.T) {
	for _, served := range []bool{false, true} {
		server := newPackageLinkServer(t, map[string]string{"owner/npm/example": ""})
		set := server.set(releaseForgejo)
		set.temporaryDir = t.TempDir()
		set.packages = []packagePublication{{kind: packageNPM, name: "example", version: "1.2.3", dir: t.TempDir(), checked: true, served: served}}
		published := false
		set.commands = fakePackageCommandRunner{runFunc: func(commandOptions) error {
			published = true
			return nil
		}}
		if err := set.publish(); err != nil {
			t.Fatal(err)
		}
		if published == served {
			t.Fatalf("served %t: published = %t", served, published)
		}
		if len(server.links) != 1 {
			t.Fatalf("served %t: linked %q; want the package", served, server.links)
		}
	}
}
