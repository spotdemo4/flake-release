package flakerelease

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// The statuses npmjs.com gives a version.
const (
	npmStatusPublished = "published"
	// npmStatusValidating is a version in the automated review that npmjs.com holds every
	// new version for, usually for a few minutes.
	npmStatusValidating = "validating"
	// npmStatusStaged is a version that a maintainer must approve with 2FA.
	npmStatusStaged = "staged"
	// npmStatusBlocked is a version that did not pass the automated review.
	npmStatusBlocked = "blocked"
	npmStatusDeleted = "deleted"
	// npmStatusHeld is a version that npmjs.com refused to take again, when it can't be
	// asked whether it is validating the version or holding it for approval.
	npmStatusHeld = "held"
)

// npmStageID matches the ID that npm stage publish prints, which approves the version.
var npmStageID = regexp.MustCompile(`\(staged with id ([0-9a-fA-F-]{36})\)`)

// npmVersion is a version that npmjs.com has, but may not serve.
type npmVersion struct {
	Version string `json:"version"`
	Status  string `json:"status"`
	// StageID identifies a staged version to npm stage approve, and is empty when unknown.
	StageID string `json:"id"`
}

// err returns why npmjs.com won't serve name@version, or nil when it does or still may.
func (held npmVersion) err(name string, version string) error {
	switch held.Status {
	case npmStatusBlocked:
		return fmt.Errorf("npmjs.com blocked %s@%s, which did not pass its automated validation", name, version)
	case npmStatusDeleted:
		return fmt.Errorf("%s@%s was unpublished from npmjs.com, which does not allow publishing it again", name, version)
	default:
		return nil
	}
}

// approval describes how a maintainer approves the staged version.
func (held npmVersion) approval() string {
	text := "in the Staged Packages tab on npmjs.com"
	if held.StageID != "" {
		text += fmt.Sprintf(" or with \"npm stage approve %s\"", held.StageID)
	}
	return text
}

// report logs why npmjs.com does not serve name@version yet. It warns unless the version is
// only being validated, since that goes live on its own.
func (held npmVersion) report(name string, version string) {
	switch held.Status {
	case npmStatusStaged:
		itemWarn("npmjs.com holds %s@%s as a staged version, which is not public until a maintainer approves it %s", name, version, held.approval())
	case npmStatusHeld:
		itemWarn("npmjs.com has %s@%s but may not serve it yet: it is either still validating it, which usually takes a few minutes, or holds it until a maintainer approves it %s", name, version, held.approval())
	default:
		status("npmjs.com is still validating it, which usually takes a few minutes, so it is not public yet")
	}
}

// lookupNPMJS returns whether npmjs.com serves name@version, or has it without serving it.
// Only a token can look up the latter, so without one, as with trusted publishing, such a
// version is reported as missing.
func lookupNPMJS(token string, name string, version string) (registryVersion, error) {
	existing, err := lookupNPM(npmjsRegistryURL, token, name, version)
	if err != nil || existing.served || token == "" {
		return existing, err
	}
	held, err := lookupNPMVersion(token, name, version)
	switch {
	case err != nil || held == nil:
		return registryVersion{}, err
	case held.Status == npmStatusPublished:
		return registryVersion{served: true}, nil
	default:
		return registryVersion{npm: held}, nil
	}
}

// lookupNPMVersion asks npmjs.com for the status of name@version. It returns nil when
// npmjs.com does not have the version.
func lookupNPMVersion(token string, name string, version string) (*npmVersion, error) {
	lookup := npmjsLookup("-/package/"+url.PathEscape(name)+"/version/"+url.PathEscape(version)+"/status", token)
	detail("GET %s", lookup.url)
	code, body, err := lookup.get()
	switch {
	case err != nil:
		return nil, err
	case code == http.StatusNotFound:
		return nil, nil
	case code == http.StatusForbidden:
		// npmjs.com does not offer version statuses for every package yet.
		return lookupNPMStagedVersion(token, name, version)
	case code != http.StatusOK:
		return nil, lookupStatusError(lookup.url, code, body, token)
	}
	var held npmVersion
	if err := json.Unmarshal(body, &held); err != nil {
		return nil, fmt.Errorf("parsing npm version status: %w", err)
	}
	switch held.Status {
	case npmStatusStaged, npmStatusValidating:
		// A staged version is validated too, before it can be approved, and only the staged
		// versions tell it from one that goes live on its own. They also have the ID to
		// approve it with, which the status lacks.
		staged, err := lookupNPMStagedVersion(token, name, version)
		switch {
		case staged != nil:
			return staged, nil
		case err != nil && held.Status == npmStatusValidating:
			return nil, fmt.Errorf("npmjs.com is still validating it, but can't be asked whether it also needs approval: %w", err)
		}
	case npmStatusPublished, npmStatusBlocked, npmStatusDeleted:
	default:
		return nil, fmt.Errorf("npmjs.com gives %s@%s the unknown status %q", name, version, held.Status)
	}
	return &held, nil
}

// lookupNPMStagedVersion looks name@version up in the package's staged versions. It
// returns nil when it is not one of them.
func lookupNPMStagedVersion(token string, name string, version string) (*npmVersion, error) {
	body, found, err := npmjsLookup("-/stage?perPage=100&package="+url.QueryEscape(name), token).find()
	if err != nil || !found {
		return nil, err
	}
	var list struct {
		Items []npmVersion `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("parsing npm staged versions: %w", err)
	}
	for _, item := range list.Items {
		if item.Version == version {
			// A staged version needs approval even while it is still being validated.
			item.Status = npmStatusStaged
			return &item, nil
		}
	}
	return nil, nil
}

func npmjsLookup(path string, token string) registryLookup {
	return registryLookup{
		url:           strings.TrimRight(npmjsRegistryURL, "/") + "/" + path,
		authorization: "Bearer " + token,
		secrets:       []string{token},
	}
}

// publishNPMJSPackage publishes the package to npmjs.com, or stages it for a maintainer to
// approve when npmjs.com does not let the credentials publish directly.
func publishNPMJSPackage(set *packagePublicationSet, publication *packagePublication, npmrc string) error {
	command := npmCommand(set, publication, npmrc, false)
	err := set.commands.run(command)
	switch {
	case err == nil:
		return nil
	case npmHoldsVersion(err):
		status("npmjs.com already has it, so it is not published again")
		return publication.resolveHeldNPMVersion(set.cfg.npmjsToken)
	case !npmRequiresStaging(err):
		return err
	}

	status("npmjs.com does not let these credentials publish directly; staging it for approval instead")
	command.args = append([]string{"stage"}, command.args...)
	output, err := set.commands.capture(command)
	switch {
	case err == nil:
		publication.npm = &npmVersion{Status: npmStatusStaged}
		if match := npmStageID.FindStringSubmatch(output); match != nil {
			publication.npm.StageID = match[1]
		}
		return nil
	case npmHoldsVersion(err):
		status("npmjs.com already has it, so it is not staged again")
		return publication.resolveHeldNPMVersion(set.cfg.npmjsToken)
	case strings.Contains(err.Error(), "Unknown command"):
		return fmt.Errorf("staging needs npm 11.15.0 or later: %w", err)
	default:
		return err
	}
}

// resolveHeldNPMVersion records why npmjs.com refused to take the version again, which it
// does alike for a version it validates, holds for approval, or blocked.
func (publication *packagePublication) resolveHeldNPMVersion(token string) error {
	name, version := publication.name, publication.version
	publication.npm = &npmVersion{Status: npmStatusHeld}
	if token == "" {
		return nil
	}
	held, err := lookupNPMVersion(token, name, version)
	switch {
	case err != nil:
		status("can't check why npmjs.com already has it: %v", err)
	case held == nil:
	case held.Status == npmStatusPublished:
		publication.npm = nil
		publication.served = true
	default:
		publication.npm = held
		return held.err(name, version)
	}
	return nil
}

// npmRequiresStaging reports whether npm publish failed because its credentials may only
// stage versions: npmjs.com refuses a stage-only token with E_STAGE_REQUIRED, and asks for
// a one-time password, which npm reports as EOTP, when the token doesn't bypass 2FA.
func npmRequiresStaging(err error) bool {
	return strings.Contains(err.Error(), "E_STAGE_REQUIRED") || strings.Contains(err.Error(), "code EOTP")
}

// npmHoldsVersion reports whether npm failed because npmjs.com already has the version but
// does not serve it. It says so for a version it is still validating too, even one that was
// published directly.
func npmHoldsVersion(err error) bool {
	return strings.Contains(err.Error(), "Cannot publish over previously staged version")
}

// confirmNPMJSVersion reports whether npmjs.com serves the version just published. npm
// publish succeeds once npmjs.com accepts a version, before it is public.
func confirmNPMJSVersion(set *packagePublicationSet, publication *packagePublication) error {
	name, version := publication.name, publication.version
	if publication.served {
		return nil
	}
	if publication.npm == nil {
		existing, err := publication.lookup(set)
		switch {
		case err != nil:
			status("npmjs.com accepted it, but can't be asked whether it is public yet: %v", err)
			return nil
		case existing.served:
			return nil
		case existing.npm == nil:
			status("npmjs.com accepted it, but does not serve it yet, as it validates new versions for a few minutes")
			return nil
		}
		if err := existing.npm.err(name, version); err != nil {
			return err
		}
		publication.npm = existing.npm
	}
	publication.npm.report(name, version)
	return nil
}
