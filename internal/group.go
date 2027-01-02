package flakerelease

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// flakePackage is a package of the flake, by its attribute path.
type flakePackage struct {
	path string
	// source is set when the package's src is a derivation, which a release builds too.
	// It is only looked up for a build.
	source bool
	// err is why the attribute at path could not be evaluated, or nil.
	err error
}

// packageGroupFunction lists the packages in a flake attribute: itself when it is one, and
// otherwise those in the set, or in the sets in it, by their names relative to it. Its
// argument is whether to look up which of them have a src that is a derivation.
const packageGroupFunction = `sources: root:
let
  list = attrs: value:
    if value.type or null == "derivation" then
      [ { inherit attrs; source = sources && (value.src or null).type or null == "derivation"; } ]
    else if builtins.isAttrs value then
      builtins.concatMap (name: list (attrs ++ [ name ]) value.${name}) (builtins.attrNames value)
    else
      throw "${if attrs == [ ] then "it" else builtins.concatStringsSep "." attrs} is neither a package nor a set of packages";
in
list [ ] root`

// packageLister lists the packages in a flake attribute.
type packageLister func(attribute string, sources bool) ([]flakePackage, error)

func nixListPackages(attribute string, sources bool) ([]flakePackage, error) {
	out, err := nixCapture("eval", "--json", ".#"+attribute, "--apply", fmt.Sprintf("(%s) %t", packageGroupFunction, sources))
	if err != nil {
		return nil, err
	}
	return parsePackageList(attribute, out)
}

func parsePackageList(attribute string, out string) ([]flakePackage, error) {
	var members []struct {
		Attrs  []string `json:"attrs"`
		Source bool     `json:"source"`
	}
	if err := json.Unmarshal([]byte(out), &members); err != nil {
		return nil, fmt.Errorf("parsing the packages in %s: %w", attribute, err)
	}
	if len(members) == 0 {
		return nil, fmt.Errorf("%s has no packages", attribute)
	}
	packages := make([]flakePackage, 0, len(members))
	for _, member := range members {
		path := []string{attribute}
		for _, attr := range member.Attrs {
			path = append(path, quoteAttribute(attr))
		}
		packages = append(packages, flakePackage{path: strings.Join(path, "."), source: member.Source})
	}
	return packages, nil
}

var plainAttribute = regexp.MustCompile(`^[A-Za-z0-9_'-]+$`)

// quoteAttribute returns an attribute's name as part of an attribute path.
func quoteAttribute(name string) string {
	if plainAttribute.MatchString(name) {
		return name
	}
	return `"` + name + `"`
}

// expandPackages replaces each attribute that is a set of packages with the packages in it.
// An attribute that could not be evaluated is kept, with its error.
func expandPackages(attributes []string, sources bool, list packageLister) []flakePackage {
	var expanded []flakePackage
	for _, attribute := range attributes {
		packages, err := list(attribute, sources)
		if err != nil {
			expanded = append(expanded, flakePackage{path: attribute, err: fmt.Errorf("evaluating %s: %w", attribute, err)})
			continue
		}
		if len(packages) != 1 || packages[0].path != attribute {
			info(dim("packages in %s: %d"), attribute, len(packages))
		}
		expanded = append(expanded, packages...)
	}
	return expanded
}

// evaluationErrors joins the errors of the packages that could not be evaluated.
func evaluationErrors(packages []flakePackage) error {
	var errs error
	for _, pkg := range packages {
		errs = errors.Join(errs, pkg.err)
	}
	return errs
}

// buildPackages builds everything of the packages that releasing them builds: each output,
// and the source that a package registry gets. Nix builds what it can when one fails.
func buildPackages(packages []flakePackage, run func(...string) error) error {
	section("Building packages")
	args := []string{"build", "--no-link", "--keep-going"}
	for _, pkg := range packages {
		item("%s", pkg.path)
		args = append(args, ".#"+pkg.path+"^*")
		if pkg.source {
			args = append(args, ".#"+pkg.path+".src")
		}
	}
	if err := run(args...); err != nil {
		return err
	}
	info("")
	info("packages built: %d", len(packages))
	return nil
}
