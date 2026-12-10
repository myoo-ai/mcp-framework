package mcpframework

import "testing"

func TestScopeTool(t *testing.T) {
	tests := []struct {
		scope   string
		tool    string
		class   Class
		allowed bool
		hold    bool
	}{
		{"*", "send_draft", External, true, false},
		{DefaultTokenScope, "send_draft", External, true, true},
		{DefaultTokenScope, "delete_label", Destructive, true, true},
		{DefaultTokenScope, "add_note", Write, true, false},
		{"get_ticket search_*", "search_tickets", Read, true, false},
		{"get_ticket search_*", "add_note", Write, false, false},
		{"@read add_note?", "add_note", Write, true, true},
		{"@read add_note?", "get_counts", Read, true, false},
		{"* !send_*", "send_draft", External, false, false},
		{"!send_* *", "send_draft", External, false, false},
		{"email://*", "get_ticket", Read, false, false},
		{"", "get_ticket", Read, false, false},
	}
	for _, tt := range tests {
		sc := MustParseScope(tt.scope)
		allowed, hold := sc.Tool(tt.tool, tt.class)
		if allowed != tt.allowed || hold != tt.hold {
			t.Errorf("ParseScope(%q).Tool(%q) = %v, %v; want %v, %v", tt.scope, tt.tool, allowed, hold, tt.allowed, tt.hold)
		}
	}
}

func TestScopeResource(t *testing.T) {
	tests := []struct {
		scope    string
		uri      string
		read     bool
		template string
		listed   bool
	}{
		{"*", "email://12", true, "email://{ticket_id}", true},
		{"email://*", "email://12/attachments/3", true, "email://{ticket_id}/attachments/{attachment_id}", true},
		{"email://12", "email://13", false, "email://{ticket_id}", true},
		{"get_ticket", "email://12", false, "email://{ticket_id}", false},
		{"* !space://*", "space://1", false, "space://{space_id}", true},
		{"skill://*", "skill://notes/SKILL.md", true, "space://{space_id}", false},
	}
	for _, tt := range tests {
		sc := MustParseScope(tt.scope)
		if got := sc.Resource(tt.uri); got != tt.read {
			t.Errorf("ParseScope(%q).Resource(%q) = %v; want %v", tt.scope, tt.uri, got, tt.read)
		}
		if got := sc.Template(tt.template); got != tt.listed {
			t.Errorf("ParseScope(%q).Template(%q) = %v; want %v", tt.scope, tt.template, got, tt.listed)
		}
	}
}

func TestParseScopeErrors(t *testing.T) {
	for _, s := range []string{"@nope", "!x?", "?"} {
		if _, err := ParseScope(s); err == nil {
			t.Errorf("ParseScope(%q) = nil error; want an error", s)
		}
	}
	const in = "get_ticket, add_note?  !send_*\temail://*"
	sc := MustParseScope(in)
	if got, want := sc.String(), "get_ticket add_note? !send_* email://*"; got != want {
		t.Errorf("ParseScope(%q).String() = %q; want %q", in, got, want)
	}
}
