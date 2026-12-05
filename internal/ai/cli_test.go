package ai

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCLIModelFromModelUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
cat >/dev/null
echo '{"result":"要約","is_error":false,"usage":{"input_tokens":3,"output_tokens":50,"cache_read_input_tokens":8000,"cache_creation_input_tokens":12000},"total_cost_usd":0.0712,"modelUsage":{"claude-haiku-5-5":{"outputTokens":5},"claude-opus-5-5":{"outputTokens":50}}}'
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := NewCLI(path, "")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Complete(context.Background(), Request{Stage: "summarize", Prompt: "p", Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "要約" || resp.Usage == nil || resp.Usage.Model != "claude-opus-5-5" || resp.Usage.CacheCreation != 12000 || resp.Usage.CostUSD != 0.0712 {
		t.Errorf("応答: %+v %+v", resp, resp.Usage)
	}
}

func TestCLIArgs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	argsFile := filepath.Join(dir, "args")
	// 引数を1行に1つずつ書き出す（空の引数も空行として残る）
	script := `#!/bin/sh
cat >/dev/null
{ for a in "$@"; do printf '%s\n' "$a"; done; printf 'ENV=%s\n' "$DISABLE_PROMPT_CACHING"; } > ` + argsFile + `
echo '{"result":"ok","is_error":false}'
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c, _ := NewCLI(path, "")
	call := func(req Request) []string {
		t.Helper()
		if _, err := c.Complete(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(argsFile)
		return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	has := func(args []string, seq ...string) bool {
		for i := range args {
			if i+len(seq) <= len(args) && strings.Join(args[i:i+len(seq)], "\x00") == strings.Join(seq, "\x00") {
				return true
			}
		}
		return false
	}

	plain := call(Request{Stage: "summarize", Prompt: "p"})
	today := time.Now().Format("2006-01-02")
	sys := ""
	for i, a := range plain {
		if a == "--system-prompt" && i+1 < len(plain) {
			sys = plain[i+1]
		}
	}
	if !strings.Contains(sys, today) || !has(plain, "--tools", "") || !has(plain, "--strict-mcp-config") || has(plain, "--allowedTools") || !has(plain, "ENV=1") {
		t.Errorf("ツールを使わない呼び出しの引数: %q", plain)
	}
	fetch := call(Request{Stage: "summarize_fallback", Prompt: "p", AllowWebFetch: true})
	if !has(fetch, "--allowedTools", "WebFetch") || has(fetch, "--system-prompt") || has(fetch, "--tools") || has(fetch, "ENV=1") {
		t.Errorf("救済要約の引数: %q", fetch)
	}
}

func TestCLIStructuredOutput(t *testing.T) {
	// --json-schema が付いたときだけ structured_output を返す。result には独り言が続いている
	c, _ := NewCLI(writeScript(t, `case "$*" in
*'--json-schema {"type":"object"}'*) echo '{"result":"{\"indexes\":[0,2]} 念のため確認すると","structured_output":{"indexes":[0,2]},"is_error":false}' ;;
*) echo '{"result":"{\"indexes\":[0,2]} 念のため確認すると","is_error":false}' ;;
esac`), "")
	resp, err := c.Complete(context.Background(), Request{Stage: "select", Prompt: "p", JSONSchema: map[string]any{"type": "object"}})
	if err != nil || resp.Text != `{"indexes":[0,2]}` {
		t.Errorf("構造化出力: %q %v", resp.Text, err)
	}

	c2, _ := NewCLI(writeScript(t, `echo '{"result":"選べませんでした","is_error":false}'`), "")
	if _, err := c2.Complete(context.Background(), Request{Stage: "select", Prompt: "p", JSONSchema: map[string]any{"type": "object"}}); err == nil {
		t.Error("structured_output がないのに成功扱いにした")
	}
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncat >/dev/null\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}
