package executor

import (
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// assertToolNameRestored sends a returned tool name through the plain and the
// streamed answer path.
func assertToolNameRestored(t *testing.T, reverseMap map[string]string, returned, want string) {
	t.Helper()
	block := fmt.Sprintf(`{"type":"tool_use","id":"toolu_1","name":%q,"input":{}}`, returned)

	plain, errPlain := restoreClaudeOAuthToolNamesFromResponse([]byte(`{"content":[`+block+`]}`), reverseMap)
	if errPlain != nil {
		t.Fatalf("plain answer with %q: %v", returned, errPlain)
	}
	if got := ojson.GetBytes(plain, "content.0.name").String(); got != want {
		t.Errorf("plain answer: %q became %q, want %q", returned, got, want)
	}

	line, errLine := restoreClaudeOAuthToolNamesFromStreamLine([]byte(`data: {"type":"content_block_start","index":0,"content_block":`+block+`}`), reverseMap)
	if errLine != nil {
		t.Fatalf("streamed answer with %q: %v", returned, errLine)
	}
	if got := ojson.GetBytes(helps.JSONPayload(line), "content_block.name").String(); got != want {
		t.Errorf("streamed answer: %q became %q, want %q", returned, got, want)
	}
}

func TestToolNamesThatLostTheirAliasPrefixAreRestored(t *testing.T) {
	reverseMap := map[string]string{
		"mcp__antique_sun__quiz_Read":                "Read",
		"mcp__antique_sun__pottery_SubagentHandback": "SubagentHandback",
		"mcp__antique_sun__marriage_Agent":           "Agent",
		"mcp__antique_sun__marriage_Bash":            "Bash",
		"mcp__docs__search":                          "mcp__docs__search",
	}
	for returned, want := range map[string]string{
		// Seen in Claude Code sessions as "No such tool available".
		"quiz_Read":                      "Read",
		"pottery_SubagentHandback":       "SubagentHandback",
		"mcp__pottery_SubagentHandback":  "SubagentHandback",
		"mcp__quiz_Read__quiz_Read":      "Read",
		"mc__antique_sun__marriage_Bash": "Bash",
		// Not the tool part of an alias, or not a lost prefix.
		"Read":              "Read",
		"quiz_Bash":         "quiz_Bash",
		"mcp__other__Read":  "mcp__other__Read",
		"mcp__docs__search": "mcp__docs__search",
	} {
		assertToolNameRestored(t, reverseMap, returned, want)
	}
}

func TestLostAliasPrefixNeverHidesADeclaredTool(t *testing.T) {
	options := claudeMCPAliasOptions{secret: "lost-prefix-caller"}
	parts, ok := parseClaudeMCPAlias(helps.ClaudeMCPToolAlias(options.secret, "Read", 0))
	if !ok {
		t.Fatal("the alias of Read does not parse")
	}
	bare := parts.toolID + "_" + parts.semantic
	owned := "mcp__caller__" + bare

	_, reverseMap := prepareClaudeOAuthToolNamesForUpstream([]byte(`{"tools":[{"name":"Read"}]}`), options)
	assertToolNameRestored(t, reverseMap, bare, "Read")
	assertToolNameRestored(t, reverseMap, owned, "Read")

	_, reverseMap = prepareClaudeOAuthToolNamesForUpstream([]byte(fmt.Sprintf(`{"tools":[{"name":"Read"},{"name":%q},{"name":%q}]}`, bare, owned)), options)
	assertToolNameRestored(t, reverseMap, bare, bare)
	assertToolNameRestored(t, reverseMap, owned, owned)
}

func TestLostAliasPrefixWithSeveralMatchesStaysUnchanged(t *testing.T) {
	reverseMap := map[string]string{
		"mcp__antique_sun__quiz_Read": "Read",
		"mcp__other_pair__quiz_Read":  "OtherRead",
	}
	assertToolNameRestored(t, reverseMap, "quiz_Read", "quiz_Read")
	assertToolNameRestored(t, reverseMap, "mcp__quiz_Read__quiz_Read", "mcp__quiz_Read__quiz_Read")
}
