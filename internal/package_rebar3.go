package flakerelease

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// rebar3Dependency is an entry of the top-level deps list of a rebar.config.
type rebar3Dependency struct {
	// app is the application the entry names.
	app string
	// pkg is its Hex package: app, or the name of a {pkg, Name} in the entry. It is empty
	// for a dependency from elsewhere, such as {app, {git, ...}}.
	pkg string
	// bare is set for an entry that is only the application's name, which rebar3 takes
	// from _checkouts when there is one there, and otherwise from Hex at any version.
	bare bool
	// start and end are the byte offsets of the entry in the file.
	start, end int
}

// rebar3Dependencies returns the entries of the top-level {deps, [...]} of a rebar.config.
// Profiles' deps are left out, as they aren't published.
func rebar3Dependencies(config []byte) ([]rebar3Dependency, error) {
	terms, err := parseErlangTerms(config)
	if err != nil {
		return nil, fmt.Errorf("parsing rebar.config: %w", err)
	}
	var list *erlangTerm
	for _, term := range terms {
		if term.kind == erlangTuple && len(term.items) == 2 && term.items[0].isAtom("deps") {
			if term.items[1].kind != erlangList {
				return nil, errors.New("rebar.config's deps is not a list")
			}
			list = &term.items[1]
		}
	}
	if list == nil {
		return nil, nil
	}
	dependencies := make([]rebar3Dependency, 0, len(list.items))
	for _, entry := range list.items {
		dependency := rebar3Dependency{start: entry.start, end: entry.end}
		switch {
		case entry.kind == erlangAtom:
			dependency.app, dependency.pkg, dependency.bare = entry.text, entry.text, true
		case entry.kind == erlangTuple && len(entry.items) >= 2 && entry.items[0].kind == erlangAtom:
			dependency.app, dependency.pkg = entry.items[0].text, entry.items[0].text
			for _, item := range entry.items[1:] {
				if item.kind != erlangTuple || len(item.items) == 0 {
					continue
				}
				if item.items[0].isAtom("pkg") && len(item.items) == 2 && item.items[1].kind == erlangAtom {
					dependency.pkg = item.items[1].text
				} else {
					// {git, ...}, {hg, ...} and the like: not from Hex.
					dependency.pkg = ""
					break
				}
			}
		default:
			return nil, fmt.Errorf("rebar.config has a dependency it can't read at offset %d", entry.start)
		}
		dependencies = append(dependencies, dependency)
	}
	return dependencies, nil
}

// rebar3Checkout returns the path, relative to dir, of the directory that dir's
// _checkouts links to for app, or nothing when it has no link for app.
func rebar3Checkout(dir string, app string) (string, error) {
	link := filepath.Join(dir, "_checkouts", app)
	info, err := os.Lstat(link)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// A directory there, rather than a link to another package of the repository, has no
	// directory of its own to find a release of, so it is left alone.
	if info.Mode()&os.ModeSymlink == 0 {
		return "", nil
	}
	destination, err := os.Readlink(link)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(destination) {
		return "", fmt.Errorf("_checkouts/%s links to the absolute path %s, which isn't in the package's src", app, destination)
	}
	target := filepath.Join(filepath.Dir(link), destination)
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		return "", fmt.Errorf("_checkouts/%s is not a directory", app)
	}
	relative, err := filepath.Rel(dir, target)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(relative), nil
}

// readRebar3Dependencies sets the publication's dependencies from its rebar.config: the
// Hex packages it requires, and among them, those it takes from _checkouts by their bare
// names, which are path dependencies, by the path of their checkouts. A checkout of a
// dependency that has a requirement of its own is only used for local builds, and the
// requirement is published as it is.
func readRebar3Dependencies(publication *packagePublication) error {
	publication.dependencies = nil
	publication.pathDependencies = nil
	config, err := os.ReadFile(publication.manifest)
	if errors.Is(err, os.ErrNotExist) || publication.manifest == "" {
		// Discovery finds rebar3 packages by their rebar.config, so only a publication made
		// up elsewhere, as in tests, has none.
		return nil
	}
	if err != nil {
		return err
	}
	dependencies, err := rebar3Dependencies(config)
	if err != nil {
		return err
	}
	for _, dependency := range dependencies {
		if dependency.pkg == "" {
			continue
		}
		pkg := dependency.pkg
		if dependency.bare {
			path, err := rebar3Checkout(publication.dir, dependency.app)
			if err != nil {
				return err
			}
			if path != "" {
				// The checkout's own package name, which may differ from its application's.
				pkg = firstNonEmpty(rebar3PackageNameFromSource(filepath.Join(publication.dir, filepath.FromSlash(path))), pkg)
				if publication.pathDependencies == nil {
					publication.pathDependencies = map[string]string{}
				}
				publication.pathDependencies[pkg] = path
			}
		}
		if !slices.Contains(publication.dependencies, pkg) {
			publication.dependencies = append(publication.dependencies, pkg)
		}
	}
	slices.Sort(publication.dependencies)
	return nil
}

// rewriteRebar3PathDependencies replaces the bare names of the path dependencies in the
// staged rebar.config with Hex requirements from the given versions, keyed by package,
// up to the next major version, and removes their checkouts, so rebar3 takes them from
// Hex. The rest of the file, comments included, is kept as it is.
func rewriteRebar3PathDependencies(publication *packagePublication, versions map[string]string) error {
	config, err := os.ReadFile(publication.manifest)
	if err != nil {
		return err
	}
	dependencies, err := rebar3Dependencies(config)
	if err != nil {
		return err
	}
	type replacement struct {
		start, end int
		text       string
	}
	var replacements []replacement
	var checkouts []string
	rewritten := map[string]bool{}
	for _, dependency := range dependencies {
		if !dependency.bare {
			continue
		}
		path, err := rebar3Checkout(publication.dir, dependency.app)
		if err != nil {
			return err
		}
		if path == "" {
			continue
		}
		pkg := firstNonEmpty(rebar3PackageNameFromSource(filepath.Join(publication.dir, filepath.FromSlash(path))), dependency.app)
		version, ok := versions[pkg]
		if !ok {
			continue
		}
		requirement, err := gleamHexRequirement(version)
		if err != nil {
			return err
		}
		// The application as the entry spells it, quoted or not.
		app := string(config[dependency.start:dependency.end])
		text := fmt.Sprintf("{%s, %q}", app, requirement)
		if pkg != dependency.app {
			text = fmt.Sprintf("{%s, %q, {pkg, %s}}", app, requirement, erlangAtomLiteral(pkg))
		}
		status("replacing checkout dependency %s with %q", dependency.app, requirement)
		replacements = append(replacements, replacement{dependency.start, dependency.end, text})
		checkouts = append(checkouts, dependency.app)
		rewritten[pkg] = true
	}
	for _, pkg := range slices.Sorted(maps.Keys(versions)) {
		if !rewritten[pkg] {
			return fmt.Errorf("rebar.config has no bare dependency on %s with a checkout", pkg)
		}
	}
	var out strings.Builder
	last := 0
	for _, r := range replacements {
		out.Write(config[last:r.start])
		out.WriteString(r.text)
		last = r.end
	}
	out.Write(config[last:])
	if err := os.WriteFile(publication.manifest, []byte(out.String()), 0o644); err != nil {
		return err
	}
	for _, app := range checkouts {
		if err := os.RemoveAll(filepath.Join(publication.dir, "_checkouts", app)); err != nil {
			return err
		}
	}
	// rebar3 builds what is left in _checkouts instead of fetching it, so an empty one
	// goes too.
	checkoutsDir := filepath.Join(publication.dir, "_checkouts")
	if entries, err := os.ReadDir(checkoutsDir); err == nil && len(entries) == 0 {
		if err := os.Remove(checkoutsDir); err != nil {
			return err
		}
	}
	return nil
}

type erlangTermKind int

const (
	erlangAtom erlangTermKind = iota
	erlangString
	erlangTuple
	erlangList
	// erlangOther is any other term, such as a number, binary, or map, which isn't read.
	erlangOther
)

// erlangTerm is a term of an Erlang consult file, as file:consult/1 reads, with its byte
// offsets in the file.
type erlangTerm struct {
	kind       erlangTermKind
	text       string
	items      []erlangTerm
	start, end int
}

func (term erlangTerm) isAtom(name string) bool {
	return term.kind == erlangAtom && term.text == name
}

// erlangTermParser reads the terms of an Erlang consult file: atoms, strings, tuples
// and lists, and skips over anything else, such as numbers, binaries, maps and
// character literals, keeping their offsets.
type erlangTermParser struct {
	src []byte
	pos int
}

// parseErlangTerms returns the terms of an Erlang consult file, each ended by a dot.
func parseErlangTerms(src []byte) ([]erlangTerm, error) {
	parser := &erlangTermParser{src: src}
	var terms []erlangTerm
	for {
		parser.skipSpace()
		if parser.pos >= len(src) {
			return terms, nil
		}
		term, err := parser.term()
		if err != nil {
			return nil, err
		}
		parser.skipSpace()
		if !parser.consume('.') {
			return nil, parser.errorf("expected a dot after a term")
		}
		terms = append(terms, term)
	}
}

func (parser *erlangTermParser) errorf(format string, args ...any) error {
	return fmt.Errorf("offset %d: %s", parser.pos, fmt.Sprintf(format, args...))
}

func (parser *erlangTermParser) peek() byte {
	if parser.pos < len(parser.src) {
		return parser.src[parser.pos]
	}
	return 0
}

func (parser *erlangTermParser) consume(b byte) bool {
	if parser.peek() == b && parser.pos < len(parser.src) {
		parser.pos++
		return true
	}
	return false
}

// skipSpace skips whitespace and comments.
func (parser *erlangTermParser) skipSpace() {
	for parser.pos < len(parser.src) {
		switch parser.src[parser.pos] {
		case '%':
			for parser.pos < len(parser.src) && parser.src[parser.pos] != '\n' {
				parser.pos++
			}
		case ' ', '\t', '\n', '\r', '\f', '\v':
			parser.pos++
		default:
			return
		}
	}
}

func (parser *erlangTermParser) term() (erlangTerm, error) {
	parser.skipSpace()
	start := parser.pos
	switch c := parser.peek(); {
	case c == '{':
		parser.pos++
		items, err := parser.sequence('}')
		return erlangTerm{kind: erlangTuple, items: items, start: start, end: parser.pos}, err
	case c == '[':
		parser.pos++
		items, err := parser.sequence(']')
		return erlangTerm{kind: erlangList, items: items, start: start, end: parser.pos}, err
	case c == '"':
		text, err := parser.quoted('"')
		return erlangTerm{kind: erlangString, text: text, start: start, end: parser.pos}, err
	case c == '\'':
		text, err := parser.quoted('\'')
		return erlangTerm{kind: erlangAtom, text: text, start: start, end: parser.pos}, err
	case c >= 'a' && c <= 'z':
		for parser.pos < len(parser.src) && isErlangNameByte(parser.src[parser.pos]) {
			parser.pos++
		}
		return erlangTerm{kind: erlangAtom, text: string(parser.src[start:parser.pos]), start: start, end: parser.pos}, nil
	case c == 0:
		return erlangTerm{}, parser.errorf("unexpected end of file")
	default:
		if err := parser.skipOther(); err != nil {
			return erlangTerm{}, err
		}
		return erlangTerm{kind: erlangOther, start: start, end: parser.pos}, nil
	}
}

// sequence reads comma-separated terms up to end, which it consumes. A list's tail
// after a | is read as one more item.
func (parser *erlangTermParser) sequence(end byte) ([]erlangTerm, error) {
	var items []erlangTerm
	parser.skipSpace()
	if parser.consume(end) {
		return items, nil
	}
	for {
		item, err := parser.term()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		parser.skipSpace()
		switch {
		case parser.consume(','), end == ']' && parser.consume('|'):
		case parser.consume(end):
			return items, nil
		default:
			return nil, parser.errorf("expected , or %c", end)
		}
	}
}

// quoted reads a string or quoted atom, with its escapes left as they are.
func (parser *erlangTermParser) quoted(quote byte) (string, error) {
	parser.pos++
	var text strings.Builder
	for parser.pos < len(parser.src) {
		c := parser.src[parser.pos]
		parser.pos++
		switch c {
		case quote:
			return text.String(), nil
		case '\\':
			if parser.pos < len(parser.src) {
				text.WriteByte(c)
				c = parser.src[parser.pos]
				parser.pos++
			}
		}
		text.WriteByte(c)
	}
	return "", parser.errorf("unterminated %c", quote)
}

// skipOther skips a term that isn't read: a number, variable-like name, character
// literal, binary or map, up to where the term it is in goes on.
func (parser *erlangTermParser) skipOther() error {
	depth := 0
	for parser.pos < len(parser.src) {
		c := parser.src[parser.pos]
		switch {
		case c == '"' || c == '\'':
			if _, err := parser.quoted(c); err != nil {
				return err
			}
			continue
		case c == '$':
			// A character literal, such as $" or $\n.
			parser.pos++
			if parser.peek() == '\\' {
				parser.pos++
			}
			parser.pos++
			continue
		case c == '%':
			parser.skipSpace()
			continue
		case c == '{' || c == '[' || c == '(' || (c == '<' && parser.next() == '<'):
			depth++
			if c == '<' {
				parser.pos++
			}
		case c == '}' || c == ']' || c == ')' || (c == '>' && parser.next() == '>'):
			if depth == 0 {
				return nil
			}
			depth--
			if c == '>' {
				parser.pos++
			}
		case depth == 0 && (c == ',' || c == '|'):
			return nil
		case depth == 0 && c == '.' && !isErlangDigit(parser.next()):
			return nil
		}
		parser.pos++
	}
	return nil
}

func (parser *erlangTermParser) next() byte {
	if parser.pos+1 < len(parser.src) {
		return parser.src[parser.pos+1]
	}
	return 0
}

// erlangAtomLiteral returns name as an Erlang atom: as it is when it can be written so,
// and otherwise quoted, as for a name that starts with a digit or an uppercase letter,
// which would read as a number or a variable, or that is a reserved word.
func erlangAtomLiteral(name string) string {
	plain := name != "" && name[0] >= 'a' && name[0] <= 'z' && !slices.Contains(erlangReservedWords, name)
	for i := 0; plain && i < len(name); i++ {
		plain = isErlangNameByte(name[i])
	}
	if plain {
		return name
	}
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(name) + "'"
}

// erlangReservedWords are the words that can only be atoms when quoted.
var erlangReservedWords = []string{
	"after", "and", "andalso", "band", "begin", "bnot", "bor", "bsl", "bsr", "bxor", "case",
	"catch", "cond", "div", "else", "end", "fun", "if", "let", "maybe", "not", "of", "or",
	"orelse", "receive", "rem", "try", "when", "xor",
}

func isErlangNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || isErlangDigit(c) || c == '_' || c == '@'
}

func isErlangDigit(c byte) bool {
	return c >= '0' && c <= '9'
}
