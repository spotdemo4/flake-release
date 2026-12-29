package flakerelease

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const testNPMStageID = "f8e7a45b-7a5f-4f31-8e6d-9dd1c6ef38c0"

// fakeNPMJS is an npmjs.com whose versions have a status by name@version. A published
// version is validating, unless publishing fails with publishError, and a staged version
// is staged, unless staging fails with stageError.
type fakeNPMJS struct {
	mu           sync.Mutex
	versions     map[string]string
	publishError string
	stageError   string
	// statusCode replaces the response to a status lookup when it is set.
	statusCode int
	// validatingStaged gives staged versions the status of a version that is still being
	// validated, which only the list of staged versions tells from any other.
	validatingStaged bool
	// stagedListFails makes the request for the list of staged versions fail.
	stagedListFails bool
	commands        []string
	requests        []string
}

func (npm *fakeNPMJS) handle(w http.ResponseWriter, r *http.Request) {
	npm.mu.Lock()
	defer npm.mu.Unlock()
	npm.requests = append(npm.requests, strings.TrimSpace(r.URL.RequestURI()+" "+r.Header.Get("Authorization")))
	if name := r.URL.Query().Get("package"); r.URL.Path == "/-/stage" {
		if npm.stagedListFails {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"list failed"}`))
			return
		}
		var items []string
		for release, state := range npm.versions {
			if version, ok := strings.CutPrefix(release, name+"@"); ok && state == npmStatusStaged {
				items = append(items, `{"id":"`+testNPMStageID+`","packageName":"`+name+`","version":"`+version+`","status":"validating"}`)
			}
		}
		_, _ = w.Write([]byte(`{"items":[` + strings.Join(items, ",") + `]}`))
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/-/package/"); ok {
		name, version, _ := strings.Cut(strings.TrimSuffix(rest, "/status"), "/version/")
		state := npm.versions[name+"@"+version]
		if state == npmStatusStaged && npm.validatingStaged {
			state = npmStatusValidating
		}
		switch {
		case npm.statusCode != 0:
			w.WriteHeader(npm.statusCode)
			_, _ = w.Write([]byte(`{"message":"lookup failed"}`))
		case state == "":
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(`{"packageName":"` + name + `","version":"` + version + `","status":"` + state + `"}`))
		}
		return
	}
	var served []string
	for release, state := range npm.versions {
		if version, ok := strings.CutPrefix(release, strings.TrimPrefix(r.URL.Path, "/")+"@"); ok && state == npmStatusPublished {
			served = append(served, `"`+version+`":{}`)
		}
	}
	if len(served) == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = w.Write([]byte(`{"versions":{` + strings.Join(served, ",") + `}}`))
}

// run runs an npm command, as npm reports it.
func (npm *fakeNPMJS) run(options commandOptions) (string, error) {
	npm.mu.Lock()
	defer npm.mu.Unlock()
	release := filepath.Base(options.dir) + "@1.2.3"
	command, state, failure := "publish", npmStatusValidating, npm.publishError
	if options.args[0] == "stage" {
		command, state, failure = "stage publish", npmStatusStaged, npm.stageError
	}
	npm.commands = append(npm.commands, command+" "+release)
	if failure != "" {
		return "", errors.New(failure)
	}
	npm.versions[release] = state
	return "+ " + release + " (staged with id " + testNPMStageID + ")", nil
}

func useFakeNPMJS(t *testing.T, npm *fakeNPMJS) {
	t.Helper()
	if npm.versions == nil {
		npm.versions = map[string]string{}
	}
	server := httptest.NewServer(http.HandlerFunc(npm.handle))
	previous := npmjsRegistryURL
	npmjsRegistryURL = server.URL + "/"
	t.Cleanup(func() {
		npmjsRegistryURL = previous
		server.Close()
	})
}

// npmjsRelease returns a release of the npm package name to npmjs.com.
func npmjsRelease(t *testing.T, cfg config, npm *fakeNPMJS, name string, dependencies ...string) preparedRelease {
	t.Helper()
	tag := parseReleaseTag(name + "/v1.2.3")
	return preparedRelease{
		releaseGroup: releaseGroup{tag: tag},
		publications: &packagePublicationSet{
			cfg:          cfg,
			releaseTag:   tag,
			temporaryDir: t.TempDir(),
			commands: fakePackageCommandRunner{
				requireFunc: func(string) error { return nil },
				runFunc: func(options commandOptions) error {
					_, err := npm.run(options)
					return err
				},
				captureFunc: npm.run,
			},
			packages: []packagePublication{{
				kind:         packageNPM,
				registry:     registryNPMJS,
				dir:          filepath.Join(t.TempDir(), name),
				name:         name,
				manifestName: name,
				version:      "1.2.3",
				dependencies: dependencies,
			}},
		},
	}
}

const (
	npmStageRequiredError = "npm error code E403\nnpm error 403 403 Forbidden - PUT https://registry.npmjs.org/a - E_STAGE_REQUIRED: this token can only stage versions"
	npmHeldVersionError   = "npm error code E409\nnpm error 409 Conflict - PUT https://registry.npmjs.org/a - Cannot publish over previously staged version \"1.2.3\"."
)

func TestNPMJSPublishStagesWhenDirectPublishingIsRefused(t *testing.T) {
	for name, publishError := range map[string]string{
		"stage-only token":         npmStageRequiredError,
		"token without 2FA bypass": "npm error code EOTP\nnpm error This operation requires a one-time password from your authenticator.",
	} {
		t.Run(name, func(t *testing.T) {
			output := captureHumanOutput(t)
			npm := &fakeNPMJS{publishError: publishError}
			useFakeNPMJS(t, npm)
			set := npmjsRelease(t, config{npmjsToken: "npm-token"}, npm, "a").publications
			if err := set.publish(); err != nil {
				t.Fatal(err)
			}
			if want := []string{"publish a@1.2.3", "stage publish a@1.2.3"}; !slices.Equal(npm.commands, want) {
				t.Fatalf("commands = %q; want %q", npm.commands, want)
			}
			if want := "warning: npmjs.com holds a@1.2.3 as a staged version, which is not public until a maintainer approves it in the Staged Packages tab on npmjs.com or with \"npm stage approve " + testNPMStageID + "\""; !strings.Contains(output.String(), want) {
				t.Fatalf("output = %q; want %q", output.String(), want)
			}
			if links := set.releaseLinks(); len(links) != 1 {
				t.Fatalf("links = %#v; want the staged version", links)
			}
		})
	}
}

func TestNPMJSPublishFailsWithoutStaging(t *testing.T) {
	npm := &fakeNPMJS{publishError: "npm error code E401\nnpm error 401 Unauthorized"}
	useFakeNPMJS(t, npm)
	set := npmjsRelease(t, config{npmjsToken: "npm-token"}, npm, "a").publications
	if err := set.publish(); err == nil || !strings.Contains(err.Error(), "401 Unauthorized") {
		t.Fatalf("error = %v; want the rejected credentials", err)
	}
	if want := []string{"publish a@1.2.3"}; !slices.Equal(npm.commands, want) {
		t.Fatalf("commands = %q; want %q", npm.commands, want)
	}
}

func TestNPMJSStagingNeedsRecentNPM(t *testing.T) {
	npm := &fakeNPMJS{publishError: npmStageRequiredError, stageError: `Unknown command: "stage"`}
	useFakeNPMJS(t, npm)
	set := npmjsRelease(t, config{npmjsToken: "npm-token"}, npm, "a").publications
	if err := set.publish(); err == nil || !strings.Contains(err.Error(), "staging needs npm 11.15.0 or later") {
		t.Fatalf("error = %v; want the npm version that staging needs", err)
	}
}

// npmjs.com refuses a version it validates, holds for approval, or blocked alike, so the
// version is looked up again, as when the lookup before publishing failed.
func TestNPMJSPublishResolvesVersionThatNPMJSHolds(t *testing.T) {
	token, trusted := config{npmjsToken: "npm-token"}, config{npmjsTrustedPublishing: true}
	const approval = "a maintainer approves it in the Staged Packages tab on npmjs.com"
	for _, test := range []struct {
		name string
		cfg  config
		// state is the version's status on npmjs.com, which a lookup can't get when
		// statusCode is set.
		state      string
		statusCode int
		status     string
		output     string
		err        string
	}{
		{name: "validating", cfg: token, state: npmStatusValidating, status: npmStatusValidating, output: "npmjs.com is still validating it"},
		{name: "staged", cfg: token, state: npmStatusStaged, status: npmStatusStaged, output: "warning: npmjs.com holds a@1.2.3 as a staged version, which is not public until " + approval},
		{name: "published", cfg: token, state: npmStatusPublished},
		{name: "blocked", cfg: token, state: npmStatusBlocked, err: "npmjs.com blocked a@1.2.3"},
		{name: "deleted", cfg: token, state: npmStatusDeleted, err: "a@1.2.3 was unpublished from npmjs.com"},
		{name: "failed lookup", cfg: token, state: npmStatusStaged, statusCode: http.StatusServiceUnavailable, status: npmStatusHeld, output: "or holds it until " + approval},
		{name: "without a token", cfg: trusted, state: npmStatusStaged, status: npmStatusHeld, output: "or holds it until " + approval},
	} {
		for command, npm := range map[string]*fakeNPMJS{
			"publish":       {publishError: npmHeldVersionError},
			"stage publish": {publishError: npmStageRequiredError, stageError: npmHeldVersionError},
		} {
			t.Run(test.name+"/"+command, func(t *testing.T) {
				output := captureHumanOutput(t)
				npm.versions = map[string]string{"a@1.2.3": test.state}
				npm.statusCode = test.statusCode
				useFakeNPMJS(t, npm)
				release := npmjsRelease(t, test.cfg, npm, "a")
				set := release.publications
				// The lookup before publishing failed, so the version is published.
				set.packages[0].checked = true
				err := set.publish()
				if test.err != "" {
					if err == nil || !strings.Contains(err.Error(), test.err) {
						t.Fatalf("error = %v; want %q", err, test.err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				var status string
				if held := set.packages[0].npm; held != nil {
					status = held.Status
				}
				if status != test.status || !strings.Contains(output.String(), test.output) {
					t.Fatalf("status = %q, output = %q; want %q, %q", status, output.String(), test.status, test.output)
				}
				wantSummary := test.status == npmStatusStaged || test.status == npmStatusHeld
				if summary := release.stagedPublications(); (len(summary) == 1) != wantSummary {
					t.Fatalf("summary = %q; want the version in it: %t", summary, wantSummary)
				}
			})
		}
	}
}

// Only the list of staged versions tells that a version being validated needs approval, so
// a run that can't get it warns, from the lookup before publishing on.
func TestNPMJSRerunWarnsWithoutStagedVersions(t *testing.T) {
	output := captureHumanOutput(t)
	npm := &fakeNPMJS{
		versions:         map[string]string{"a@1.2.3": npmStatusStaged},
		publishError:     npmHeldVersionError,
		validatingStaged: true,
		stagedListFails:  true,
	}
	useFakeNPMJS(t, npm)
	release := npmjsRelease(t, config{npmjsToken: "npm-token"}, npm, "a")
	if err := release.publications.checkRegistries(); err != nil {
		t.Fatal(err)
	}
	if err := release.publications.publish(); err != nil {
		t.Fatal(err)
	}
	if want := "or holds it until a maintainer approves it"; !strings.Contains(output.String(), want) {
		t.Fatalf("output = %q; want %q", output.String(), want)
	}
	if summary := release.stagedPublications(); len(summary) != 1 {
		t.Fatalf("summary = %q; want the version in it", summary)
	}
}

func TestNPMJSPublishReportsVersionThatIsNotPublicYet(t *testing.T) {
	for _, test := range []struct {
		name       string
		cfg        config
		statusCode int
		want       string
	}{
		{"validating", config{npmjsToken: "npm-token"}, 0, "npmjs.com is still validating it"},
		{"without a token", config{npmjsTrustedPublishing: true}, 0, "npmjs.com accepted it, but does not serve it yet"},
		{"failed lookup", config{npmjsToken: "npm-token"}, http.StatusServiceUnavailable, "can't be asked whether it is public yet"},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := captureHumanOutput(t)
			npm := &fakeNPMJS{}
			useFakeNPMJS(t, npm)
			set := npmjsRelease(t, test.cfg, npm, "a").publications
			set.packages[0].checked = true
			npm.statusCode = test.statusCode
			if err := set.publish(); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), test.want) || strings.Contains(output.String(), "warning") {
				t.Fatalf("output = %q; want %q without a warning", output.String(), test.want)
			}
		})
	}
}

func TestNPMJSHeldVersionIsNotPublishedAgain(t *testing.T) {
	for _, state := range []string{npmStatusValidating, npmStatusStaged} {
		t.Run(state, func(t *testing.T) {
			npm := &fakeNPMJS{versions: map[string]string{"a@1.2.3": state}}
			useFakeNPMJS(t, npm)
			set := npmjsRelease(t, config{npmjsToken: "npm-token"}, npm, "a").publications
			for _, step := range []func() error{set.checkRegistries, func() error { return set.verify(nil) }, set.publish} {
				if err := step(); err != nil {
					t.Fatal(err)
				}
			}
			if len(npm.commands) != 0 {
				t.Fatalf("commands = %q; want none", npm.commands)
			}
			if links := set.releaseLinks(); len(links) != 1 {
				t.Fatalf("links = %#v; want the version npmjs.com has", links)
			}
		})
	}
}

func TestNPMJSRefusedVersionFails(t *testing.T) {
	for state, want := range map[string]string{
		npmStatusBlocked: "npmjs.com blocked a@1.2.3, which did not pass its automated validation",
		npmStatusDeleted: "a@1.2.3 was unpublished from npmjs.com, which does not allow publishing it again",
	} {
		npm := &fakeNPMJS{versions: map[string]string{"a@1.2.3": state}}
		useFakeNPMJS(t, npm)
		set := npmjsRelease(t, config{npmjsToken: "npm-token"}, npm, "a").publications
		if err := set.checkRegistries(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v; want %q", state, err, want)
		}
	}
}

func TestLookupNPMJS(t *testing.T) {
	const release = "@scope/a@1.2.3"
	for _, test := range []struct {
		name       string
		token      string
		state      string
		statusCode int
		validating bool
		listFails  bool
		served     bool
		status     string
		stageID    string
		err        string
	}{
		{name: "missing", token: "npm-token"},
		{name: "published", token: "npm-token", state: npmStatusPublished, served: true},
		{name: "validating", token: "npm-token", state: npmStatusValidating, status: npmStatusValidating},
		{name: "staged", token: "npm-token", state: npmStatusStaged, status: npmStatusStaged, stageID: testNPMStageID},
		{name: "staged while validating", token: "npm-token", state: npmStatusStaged, validating: true, status: npmStatusStaged, stageID: testNPMStageID},
		{name: "staged without the list", token: "npm-token", state: npmStatusStaged, listFails: true, status: npmStatusStaged},
		{name: "validating without the list", token: "npm-token", state: npmStatusValidating, listFails: true, err: "list failed"},
		{name: "staged without version statuses", token: "npm-token", state: npmStatusStaged, statusCode: http.StatusForbidden, status: npmStatusStaged, stageID: testNPMStageID},
		{name: "missing without version statuses", token: "npm-token", statusCode: http.StatusForbidden},
		{name: "staged without a token", state: npmStatusStaged},
		{name: "unknown status", token: "npm-token", state: "paused", err: `unknown status "paused"`},
		{name: "failed", token: "npm-token", statusCode: http.StatusServiceUnavailable, err: "lookup failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			npm := &fakeNPMJS{statusCode: test.statusCode, validatingStaged: test.validating, stagedListFails: test.listFails, versions: map[string]string{release: test.state}}
			useFakeNPMJS(t, npm)
			existing, err := lookupNPMJS(test.token, "@scope/a", "1.2.3")
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) {
					t.Fatalf("error = %v; want %q", err, test.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var held npmVersion
			if existing.npm != nil {
				held = *existing.npm
			}
			if existing.served != test.served || held.Status != test.status || held.StageID != test.stageID {
				t.Fatalf("lookup = served %t, %+v; want served %t, status %q, ID %q", existing.served, held, test.served, test.status, test.stageID)
			}
			if test.status == npmStatusValidating && !slices.Contains(npm.requests, "/-/package/@scope%2Fa/version/1.2.3/status Bearer npm-token") {
				t.Fatalf("requests = %q; want the version's status with the token", npm.requests)
			}
		})
	}
}

// npmjs.com accepts a package whose dependencies are not public, so a run stages every
// package for approval at once.
func TestNPMJSStagedDependencyDoesNotHoldBackDependent(t *testing.T) {
	output := captureHumanOutput(t)
	npm := &fakeNPMJS{publishError: npmStageRequiredError}
	useFakeNPMJS(t, npm)
	cfg := config{npmjsToken: "npm-token"}
	prepared := []preparedRelease{npmjsRelease(t, cfg, npm, "b", "a"), npmjsRelease(t, cfg, npm, "a")}
	released, err := publishPreparedPackages(cfg, prepared)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a/v1.2.3", "b/v1.2.3"}; !slices.Equal(released, want) {
		t.Fatalf("released = %q; want %q", released, want)
	}
	for _, name := range []string{"a", "b"} {
		if want := "warning: released, but " + name + "@1.2.3 waits for approval in the Staged Packages tab on npmjs.com"; !strings.Contains(output.String(), want) {
			t.Fatalf("output = %q; want %q", output.String(), want)
		}
	}
}

func TestPlanShowsVersionsThatNPMJSHolds(t *testing.T) {
	for state, want := range map[string]planNode{
		npmStatusValidating: {note: "already published, still being validated"},
		npmStatusStaged:     {note: "already published, waiting for approval on npmjs.com"},
		npmStatusBlocked:    {blocked: "blocked on npmjs.com"},
	} {
		npm := &fakeNPMJS{versions: map[string]string{"a@1.2.3": state}}
		useFakeNPMJS(t, npm)
		cfg := config{npmjsToken: "npm-token"}
		ready := npmjsRelease(t, cfg, npm, "a")
		node := planPublication(cfg, releaseForgejo, ready, ready.publications.packages[0])
		if node.note != want.note || node.blocked != want.blocked {
			t.Errorf("%s: node = %+v; want %+v", state, node, want)
		}
	}
}
