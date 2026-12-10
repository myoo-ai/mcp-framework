package mcpframework

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Class says what a tool does. It sets the tool's annotations and the approval hint harnesses read
// (_meta.approval), and scopes select tools by class.
type Class uint8

const (
	// Read looks things up and changes nothing.
	Read Class = iota
	// Write changes data inside the application.
	Write
	// Destructive deletes or overwrites data.
	Destructive
	// External reaches people or systems outside the application, for example by sending an email.
	External
	// Navigate moves the user's open page and changes no data.
	Navigate
)

var classNames = [...]string{Read: "read", Write: "write", Destructive: "destructive", External: "external", Navigate: "navigate"}

func (c Class) String() string {
	if int(c) < len(classNames) {
		return classNames[c]
	}
	return fmt.Sprintf("class(%d)", uint8(c))
}

// ParseClass returns the class of a name such as "read".
func ParseClass(name string) (Class, bool) {
	for i, n := range classNames {
		if n == name {
			return Class(i), true
		}
	}
	return 0, false
}

// MarshalText writes the class name.
func (c Class) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

// UnmarshalText reads a class name.
func (c *Class) UnmarshalText(b []byte) error {
	v, ok := ParseClass(string(b))
	if !ok {
		return fmt.Errorf("unknown tool class %q", b)
	}
	*c = v
	return nil
}

// Approval hints for harnesses, sent as _meta.approval.
const (
	Auto    = "auto"    // run without asking
	Ask     = "ask"     // ask unless the user allowed writes
	Confirm = "confirm" // always ask
)

// Exposure marks what a tool's results expose an agent to. Together with the [External] class these are the three
// parts of the lethal trifecta (https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/), and a harness can refuse
// to give an agent all three.
type Exposure uint8

const (
	// PrivateData marks results that are not public, for example someone's mail.
	PrivateData Exposure = 1 << iota
	// UntrustedContent marks results that third parties wrote, for example received mail or comments.
	UntrustedContent
)

// Tool describes a tool. Register it with [Server.Tool].
type Tool struct {
	Name        string
	Title       string
	Description string
	Class       Class
	// Approval overrides the class's hint, for example Auto for a write the user can undo.
	Approval string
	Exposes  Exposure
	// InputSchema is the schema of the arguments. Nil infers it from the handler's input type.
	InputSchema *jsonschema.Schema
	// Properties adjust properties of the inferred schema, for constraints a Go type can't express.
	Properties map[string]func(*jsonschema.Schema)
}

// Enum limits a string property to values.
func Enum(values ...string) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		s.Enum = make([]any, len(values))
		for i, v := range values {
			s.Enum[i] = v
		}
	}
}

// Between limits a number property to [lo, hi].
func Between(lo, hi float64) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) { s.Minimum, s.Maximum = &lo, &hi }
}

// Items applies f to the items of an array property.
func Items(f func(*jsonschema.Schema)) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) { f(s.Items) }
}

// MustSchema parses a JSON schema written in code. It panics on invalid JSON.
func MustSchema(s string) *jsonschema.Schema {
	var out jsonschema.Schema
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		panic(err)
	}
	return &out
}

func (t *Tool) hint() string {
	if t.Approval != "" {
		return t.Approval
	}
	switch t.Class {
	case Read, Navigate:
		return Auto
	case Destructive, External:
		return Confirm
	}
	return Ask
}

// exposure lists the trifecta parts of t for _meta.trifecta.
func (t *Tool) exposure() []string {
	var out []string
	if t.Exposes&PrivateData != 0 {
		out = append(out, "private-data")
	}
	if t.Exposes&UntrustedContent != 0 {
		out = append(out, "untrusted-content")
	}
	if t.Class == External {
		out = append(out, "external-communication")
	}
	return out
}

// definition builds the SDK tool. in is the inferred input schema, used when t has none.
func (t *Tool) definition(in *jsonschema.Schema) *mcp.Tool {
	schema := t.InputSchema
	if schema == nil {
		schema = in
		plain(schema)
		if schema.Properties == nil {
			schema.Properties = map[string]*jsonschema.Schema{}
		}
		for prop, f := range t.Properties {
			p := schema.Properties[prop]
			if p == nil {
				panic(fmt.Sprintf("tool %s: no property %s", t.Name, prop))
			}
			f(p)
		}
	}
	ann := &mcp.ToolAnnotations{Title: t.Title, DestructiveHint: new(false), OpenWorldHint: new(false)}
	switch t.Class {
	case Read:
		ann.ReadOnlyHint, ann.IdempotentHint = true, true
	case Navigate:
		ann.IdempotentHint = true
	case Destructive:
		ann.DestructiveHint = new(true)
	case External:
		ann.OpenWorldHint = new(true)
	}
	meta := mcp.Meta{"approval": t.hint()}
	if e := t.exposure(); len(e) > 0 {
		meta["trifecta"] = e
	}
	return &mcp.Tool{Name: t.Name, Title: t.Title, Description: t.Description, InputSchema: schema, Annotations: ann, Meta: meta}
}

// plain drops the "null" type that inference adds to slices and pointers, since an absent field already means unset.
func plain(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if len(s.Types) == 2 && s.Types[0] == "null" {
		s.Type, s.Types = s.Types[1], nil
	}
	for _, p := range s.Properties {
		plain(p)
	}
	plain(s.Items)
}

// JSON is the default result encoding. It sends v as JSON text without HTML escaping, so text with < and > stays
// readable for the model, and as structured content.
func JSON(v any) (*mcp.CallToolResult, error) {
	b, err := Marshal(v)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}, StructuredContent: v}, nil
}

// Marshal is json.Marshal without HTML escaping.
func Marshal(v any) ([]byte, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(b.String(), "\n")), nil
}

// Text is a plain text or markdown result.
func Text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// resultText joins the text content of r, for the audit log.
func resultText(r *mcp.CallToolResult) string {
	if r == nil {
		return ""
	}
	var parts []string
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, "\n")
}
