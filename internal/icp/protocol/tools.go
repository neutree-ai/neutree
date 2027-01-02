package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

const (
	toolCustom       = "custom"
	toolSearch       = "tool_search"
	toolNamespace    = "namespace"
	itemCustomCall   = "custom_tool_call"
	itemCustomOutput = "custom_tool_call_output"
	itemSearchCall   = "tool_search_call"
	itemSearchOutput = "tool_search_output"
	itemMoreTools    = "additional_tools"
	maxToolName      = 64
	maxNamespace     = 256
)

// ToolRef is the client's identity of a tool that reaches the upstream as a plain function.
// It is zero when the client declared the same function.
type ToolRef struct{ Type, Namespace, Name string }

// ToolRefs holds the declarations that differ from the upstream function, by upstream name.
func (r Request) ToolRefs() map[string]ToolRef {
	refs := make(map[string]ToolRef)

	for _, t := range r.Tools {
		if t.Client != (ToolRef{}) {
			refs[t.Name] = t.Client
		}
	}

	return refs
}

// toolNameRune runs for every tool in a namespace, where a regular expression is too slow.
func toolNameRune(r rune) rune {
	if 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_' || r == '-' {
		return r
	}

	return '_'
}

// flatToolName joins a namespace and a name into a function name that upstreams accept. It adds a
// hash when other names could give the same result. It never looks at the other tools of a request,
// because a name that changes between turns breaks the cached prefix.
func flatToolName(namespace, name string) string {
	if namespace == "" || namespace == "functions" {
		return name
	}

	prefix := strings.TrimSuffix(namespace, "__")
	full := prefix + "__" + name
	flat := strings.Map(toolNameRune, full)

	if flat == full && len(flat) <= maxToolName && strings.LastIndex(full, "__") == len(prefix) {
		return flat
	}

	return hashedToolName(flat, namespace, name)
}

func hashedToolName(flat, namespace, name string) string {
	sum := sha256.Sum256([]byte(namespace + "\x00" + name))
	suffix := "_" + hex.EncodeToString(sum[:4])

	return flat[:min(len(flat), maxToolName-len(suffix))] + suffix
}

// requestToolName is the upstream name of a tool that a request declares or refers to.
func requestToolName(wire ID, kind, namespace, name string) string {
	flat := flatToolName(namespace, name)
	// Only Responses has a tool_search type, which takes this name.
	if wire == OpenAIResponses && flat == toolSearch && kind != toolSearch {
		return hashedToolName(flat, namespace, name)
	}

	return flat
}

func namespacedRef(kind, namespace, name string) ToolRef {
	if kind == "" && flatToolName(namespace, name) == name {
		return ToolRef{}
	}

	return ToolRef{Type: kind, Namespace: namespace, Name: name}
}

type toolDef struct {
	Tool
	Type, Execution string
	Function        *Tool
	Custom          *customTool
	Format          customFormat
	Tools           json.RawMessage
	InputSchema     json.RawMessage `json:"input_schema"`
}

type customTool struct {
	Name, Description string
	Format            customFormat
}

type customFormat struct {
	Syntax, Definition string
	Grammar            struct{ Syntax, Definition string }
}

type toolSet struct {
	wire    ID
	dropped *Dropped
	tools   []Tool
	names   map[string]ToolRef
}

var knownTools = []string{"", typeFunction, toolCustom, toolNamespace, toolSearch}

// add returns the function names of the definitions, including those already declared.
func (s *toolSet) add(raw json.RawMessage, namespace string) ([]string, error) {
	if isNull(raw) {
		return nil, nil
	}

	defs, err := decodeList[toolDef](raw, knownTools)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(defs))

	for _, d := range defs {
		if s.wire == OpenAIResponses && d.Type == toolNamespace && namespace == "" {
			if d.Name == "" {
				return nil, errors.New("tool name is required")
			}

			// Each tool in it processes the whole name.
			if len(d.Name) > maxNamespace {
				return nil, errors.New("tool namespace name is too long")
			}

			inside, err := s.add(d.Tools, d.Name)
			if err != nil {
				return nil, err
			}

			names = append(names, inside...)

			continue
		}

		t, ok := d.function(s.wire)
		if !ok {
			s.dropped.add("tools." + d.Type)
			continue
		}

		if t.Name == "" {
			return nil, errors.New("tool name is required")
		}

		name := requestToolName(s.wire, t.Client.Type, namespace, t.Name)
		if t.Client.Type != "" || name != t.Name {
			t.Client.Namespace, t.Client.Name = namespace, t.Name
		}

		t.Name = name
		names = append(names, t.Name)

		// A conversation can load the same tool again, and upstreams reject duplicate names.
		if declared, ok := s.names[t.Name]; ok {
			if declared != t.Client {
				s.dropped.add("tools.name_conflict")
			}

			continue
		}

		if s.names == nil {
			s.names = make(map[string]ToolRef)
		}

		s.names[t.Name] = t.Client
		s.tools = append(s.tools, t)
	}

	return names, nil
}

func (d toolDef) function(wire ID) (Tool, bool) {
	t := d.Tool

	switch {
	case wire == AnthropicMessages && (d.Type == "" || d.Type == toolCustom):
		t.Parameters = d.InputSchema
	case wire == OpenAIResponses && d.Type == typeFunction:
	case wire == OpenAIResponses && d.Type == toolCustom:
		t = customTool{d.Name, d.Description, d.Format}.function()
	case wire == OpenAIResponses && d.Type == toolSearch && d.Execution == "client":
		t.Name, t.Client.Type = toolSearch, toolSearch
	case wire == OpenAIChat && (d.Type == "" || d.Type == typeFunction) && d.Function != nil:
		t = *d.Function
	case wire == OpenAIChat && d.Type == toolCustom && d.Custom != nil:
		t = d.Custom.function()
	default:
		return Tool{}, false
	}

	return t, true
}

func (c customTool) function() Tool {
	description := c.Description + "\n\nCall this tool with a JSON object. Its `input` string holds the complete raw text."

	syntax, definition := c.Format.Syntax, c.Format.Definition
	if definition == "" {
		syntax, definition = c.Format.Grammar.Syntax, c.Format.Grammar.Definition
	}

	if definition != "" {
		description += " The raw text must match this " + syntax + " grammar:\n" + definition
	}

	return Tool{
		Name:        c.Name,
		Description: strings.TrimSpace(description),
		Parameters:  json.RawMessage(`{"type":"object","properties":{"input":{"type":"string"}},"required":["input"],"additionalProperties":false}`),
		Client:      ToolRef{Type: toolCustom},
	}
}

const (
	customOpen  = `{"input":"`
	customClose = `"}`
)

func customArguments(input string) string {
	return customOpen + escapeString(input) + customClose
}

func escapeString(s string) string {
	b, _ := MarshalNoEscape(s)
	return string(b[1 : len(b)-1])
}
