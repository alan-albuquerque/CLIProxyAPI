package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type reminderSeparatorTransport func(*http.Request) (*http.Response, error)

func (f reminderSeparatorTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const reminderSeparatorSessionID = "33333333-4444-4555-8666-777777777777"

// sendReminderSeparatorRequest runs one cloaked Claude Code request and returns
// the body Anthropic would receive.
func sendReminderSeparatorRequest(t *testing.T, executor *ClaudeExecutor, messages string) []byte {
	t.Helper()
	var body []byte
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(reminderSeparatorTransport(func(r *http.Request) (*http.Response, error) {
		var errRead error
		if body, errRead = io.ReadAll(r.Body); errRead != nil {
			return nil, errRead
		}
		return &http.Response{StatusCode: http.StatusOK, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))}, nil
	})))
	auth := &cliproxyauth.Auth{
		ID:         "auth-reminder-separator",
		Provider:   "claude",
		Attributes: map[string]string{"api_key": "sk-ant-oat-reminder-separator"},
		Metadata:   map[string]any{"account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
	}
	payload := []byte(`{"model":"claude-opus-5-6","max_tokens":100,"system":[{"type":"text","text":"caller system prompt","cache_control":{"type":"ephemeral"}}],"tools":[{"name":"Bash","description":"shell","input_schema":{"type":"object"}}],"messages":[` + messages + `]}`)
	headers := http.Header{
		"User-Agent":               {"claude-cli/2.1.355 (external, t3-code, agent-sdk/0.3.321)"},
		"X-App":                    {"cli"},
		"Anthropic-Beta":           {"claude-code-20250219"},
		"X-Claude-Code-Session-Id": {reminderSeparatorSessionID},
	}
	if _, errExecute := executor.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: headers}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	return body
}

func firstMessageTexts(body []byte) []string {
	var texts []string
	ojson.GetBytes(body, "messages.0.content").ForEach(func(_, block ojson.Result) bool {
		texts = append(texts, block.Get("text").String())
		return true
	})
	return texts
}

func TestClaudeExecutor_SeparatesLeadingSystemReminder(t *testing.T) {
	const opening = `{"role":"user","content":[{"type":"text","text":"<system-reminder>\nrules\n</system-reminder>"},{"type":"text","text":"do it"}]},{"role":"system","content":"# Environment"}`
	const nextTurn = `,{"role":"assistant","content":[{"type":"text","text":"Checking."},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"echo"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"one"}]}`

	executor := NewClaudeExecutor(&config.Config{})
	first := firstMessageTexts(sendReminderSeparatorRequest(t, executor, opening))
	second := firstMessageTexts(sendReminderSeparatorRequest(t, executor, opening+nextTurn))

	if len(first) != 4 {
		t.Fatalf("first message blocks = %q, want date reminder, separator, reminder, prompt", first)
	}
	if !isClaudeCodeCurrentDateReminder(first[0]) || first[1] != claudeReminderSeparator || first[2] != "<system-reminder>\nrules\n</system-reminder>" || first[3] != "do it" {
		t.Fatalf("first message blocks = %q, want date reminder, separator, reminder, prompt", first)
	}
	if strings.Join(first, "\x00") != strings.Join(second, "\x00") {
		t.Fatalf("first message changed between turns: %q then %q", first, second)
	}
}

func TestClaudeExecutor_LeavesFirstMessageWithoutReminderAlone(t *testing.T) {
	for name, content := range map[string]string{
		"prompt first": `[{"type":"text","text":"do it"},{"type":"text","text":"<system-reminder>\nrules\n</system-reminder>"}]`,
		"string":       `"do it"`,
		"tool result":  `[{"type":"tool_result","tool_use_id":"toolu_0","content":"<system-reminder>\nrules\n</system-reminder>"},{"type":"text","text":"do it"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			body := sendReminderSeparatorRequest(t, NewClaudeExecutor(&config.Config{}), `{"role":"user","content":`+content+`}`)
			for _, text := range firstMessageTexts(body) {
				if text == claudeReminderSeparator {
					t.Fatalf("separator added to a message that does not start with a reminder: %s", body)
				}
			}
		})
	}
}
