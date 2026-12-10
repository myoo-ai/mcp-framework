package mcpframework

import (
	"fmt"
	"strings"
)

// Scope decides which tools and resources an identity may use, and which of its calls wait for a person.
//
// It is written as a list of entries separated by spaces or commas:
//
//	get_ticket      a tool
//	get_*           tools matching a pattern, where * matches any text
//	@read           every tool of a class (@read, @write, @destructive, @external, @navigate)
//	email://*       resources whose URI matches the pattern
//	*               every tool and every resource
//
// A trailing ? allows the matching calls but holds each one until a person approves it. A leading ! refuses
// matching calls, whatever other entries allow. "* @destructive? @external?" allows everything and holds deletions
// and messages that leave the application.
//
// The zero Scope allows nothing.
type Scope struct {
	entries []scopeEntry
}

type scopeEntry struct {
	pattern  string
	class    Class
	isClass  bool
	resource bool
	any      bool
	hold     bool
	deny     bool
}

// Full allows every tool and resource without holding any call. Sessions of the application's own pages use it,
// because the harness in the page asks the user itself.
var Full = MustParseScope("*")

// DefaultTokenScope is the scope new tokens should get unless the user picks one. It allows everything and holds
// deletions and calls that reach outside the application.
const DefaultTokenScope = "* @destructive? @external?"

// ParseScope parses the scope syntax described at [Scope].
func ParseScope(s string) (Scope, error) {
	var sc Scope
	for f := range strings.FieldsFuncSeq(s, func(r rune) bool { return r == ' ' || r == ',' || r == '\n' || r == '\t' }) {
		e := scopeEntry{}
		if rest, ok := strings.CutPrefix(f, "!"); ok {
			e.deny, f = true, rest
		}
		if rest, ok := strings.CutSuffix(f, "?"); ok {
			e.hold, f = true, rest
		}
		if e.deny && e.hold {
			return Scope{}, fmt.Errorf("scope entry %q both refuses and holds", f)
		}
		switch {
		case f == "":
			return Scope{}, fmt.Errorf("empty scope entry in %q", s)
		case f == "*":
			e.any = true
		case strings.HasPrefix(f, "@"):
			c, ok := ParseClass(f[1:])
			if !ok {
				return Scope{}, fmt.Errorf("unknown tool class %q", f)
			}
			e.class, e.isClass = c, true
		case strings.Contains(f, "://"):
			e.resource = true
		}
		e.pattern = f
		sc.entries = append(sc.entries, e)
	}
	return sc, nil
}

// MustParseScope is ParseScope for scopes written in code. It panics on a syntax error.
func MustParseScope(s string) Scope {
	sc, err := ParseScope(s)
	if err != nil {
		panic(err)
	}
	return sc
}

// String returns the scope in the syntax ParseScope reads.
func (s Scope) String() string {
	parts := make([]string, len(s.entries))
	for i, e := range s.entries {
		p := e.pattern
		if e.deny {
			p = "!" + p
		}
		if e.hold {
			p += "?"
		}
		parts[i] = p
	}
	return strings.Join(parts, " ")
}

// IsZero reports whether the scope has no entries and so allows nothing.
func (s Scope) IsZero() bool { return len(s.entries) == 0 }

// Tool reports whether a tool may be called and whether its calls wait for a person.
func (s Scope) Tool(name string, class Class) (allowed, hold bool) {
	for _, e := range s.entries {
		if e.resource {
			continue
		}
		match := e.any || (e.isClass && e.class == class) || (!e.isClass && glob(e.pattern, name))
		if !match {
			continue
		}
		if e.deny {
			return false, false
		}
		allowed = true
		hold = hold || e.hold
	}
	return allowed, hold
}

// Resource reports whether the resource at uri may be read.
func (s Scope) Resource(uri string) bool {
	allowed := false
	for _, e := range s.entries {
		if !e.any && !e.resource {
			continue
		}
		if e.any || glob(e.pattern, uri) {
			if e.deny {
				return false
			}
			allowed = true
		}
	}
	return allowed
}

// Template reports whether the scope allows the scheme of a resource template, so the template is listed. Denied
// entries don't hide a template, because they can deny only some of its URIs.
func (s Scope) Template(template string) bool {
	scheme, _, _ := strings.Cut(template, "://")
	for _, e := range s.entries {
		if e.deny {
			continue
		}
		if e.any {
			return true
		}
		if !e.resource {
			continue
		}
		pscheme, _, _ := strings.Cut(e.pattern, "://")
		if glob(pscheme, scheme) {
			return true
		}
	}
	return false
}

// glob matches s against pattern, where * stands for any text, including none.
func glob(pattern, s string) bool {
	first, rest, wild := strings.Cut(pattern, "*")
	if !wild {
		return pattern == s
	}
	if !strings.HasPrefix(s, first) {
		return false
	}
	s = s[len(first):]
	for {
		if glob(rest, s) {
			return true
		}
		if s == "" {
			return false
		}
		s = s[1:]
	}
}
