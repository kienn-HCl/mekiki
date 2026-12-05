package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// ツール制限。-p（非対話）モードでは権限が必要なツールは自動拒否されるが、
// 読み取り系は権限なしで動くため、信頼できない本文を渡す呼び出しでは明示的に塞ぐ。
// WebFetchを使わせる場合は --allowedTools での明示が必須（ないと自動拒否される）。
const (
	fallbackAllowedTools    = "WebFetch"
	fallbackDisallowedTools = "WebSearch Bash Read Glob Grep Edit Write"
)

// ツールを使わない呼び出し（選定・要約・まとめ）では、Claude Code の既定のシステムプロンプトと
// 組み込みツール・MCPサーバを外し、この短い指示に置き換える。既定のプロンプトはコーディング支援向けの長い指示で、
// 毎回の固定の入力になっていた。指示の中身はすべてユーザー側のプロンプトにあるので要らない。
// 既定のプロンプトにあった今日の日付だけは、記事の新しさの判断に使うので入れる。
// プロンプトは毎回違う記事で読み返されることがないので、キャッシュにも書かない（書き込みは通常の入力より割高）。
// WebFetch を使う救済要約は、ツールの使い方の指示に頼るので既定のプロンプトのままにする。
const plainSystemPrompt = "あなたは RSS リーダー mekiki の中で文章を処理する部品です。" +
	"ユーザーのメッセージの指示に正確に従い、求められた出力だけを返してください。今日の日付は %s です。"

// CLI は claude -p（Claude Code CLI）経由の呼び出し。サーバでログイン済みのClaude Codeを使う。
type CLI struct {
	path  string
	model string
}

func NewCLI(path, model string) (*CLI, error) {
	if path == "" {
		path = "claude"
	}
	if _, err := exec.LookPath(path); err != nil {
		return nil, fmt.Errorf("claude コマンドが見つかりません（%s）: %w", path, err)
	}
	return &CLI{path: path, model: model}, nil
}

// Name はログと再生ツールの応答キャッシュの鍵に使う。システムプロンプトや出力の受け取り方を変えたら版を上げる。
func (c *CLI) Name() string {
	if c.model != "" {
		return "cli/plain3:" + c.model
	}
	return "cli/plain3"
}

func (c *CLI) Complete(ctx context.Context, req Request) (Response, error) {
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	args := []string{"-p", "--output-format", "json"}
	if c.model != "" {
		args = append(args, "--model", c.model)
	}
	if req.AllowWebFetch {
		args = append(args, "--allowedTools", fallbackAllowedTools, "--disallowedTools", fallbackDisallowedTools)
	} else {
		args = append(args, "--system-prompt", fmt.Sprintf(plainSystemPrompt, time.Now().Format("2006-01-02")),
			"--tools", "", "--strict-mcp-config")
	}
	if req.JSONSchema != nil {
		schema, err := json.Marshal(req.JSONSchema)
		if err != nil {
			return Response{}, err
		}
		args = append(args, "--json-schema", string(schema))
	}
	cmd := exec.CommandContext(ctx, c.path, args...)
	if !req.AllowWebFetch {
		cmd.Env = append(os.Environ(), "DISABLE_PROMPT_CACHING=1")
	}
	// プロンプトは必ずstdinで渡す。引数だと長い本文でLinuxの単一引数長上限（128KiB）を超える
	cmd.Stdin = strings.NewReader(req.Prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Response{}, errors.New("タイムアウト")
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 500 {
			msg = msg[len(msg)-500:]
		}
		return Response{}, fmt.Errorf("claude CLIが異常終了 (%v): %s", err, msg)
	}

	var out struct {
		Result           string          `json:"result"`
		StructuredOutput json.RawMessage `json:"structured_output"`
		IsError          bool            `json:"is_error"`
		Usage            *struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
		TotalCostUSD float64 `json:"total_cost_usd"`
		// モデルごとの内訳。補助の処理で別のモデルが混ざることがあるので、出力の多いものを主なモデルとみなす
		ModelUsage map[string]struct {
			OutputTokens int64 `json:"outputTokens"`
		} `json:"modelUsage"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		// JSONで返らなかった場合は生stdout全体を生成テキストとして扱う
		return Response{Text: strings.TrimSpace(stdout.String())}, nil
	}
	if out.IsError {
		return Response{}, fmt.Errorf("claudeがエラーを返却: %.500s", out.Result)
	}
	resp := Response{Text: strings.TrimSpace(out.Result)}
	if req.JSONSchema != nil {
		// スキーマに合う出力が得られないまま終わると structured_output が付かない
		if len(out.StructuredOutput) == 0 {
			return Response{}, fmt.Errorf("スキーマに合う出力が返りませんでした: %.500s", out.Result)
		}
		resp.Text = string(out.StructuredOutput)
	}
	if out.Usage != nil {
		resp.Usage = &Usage{
			Input:         out.Usage.InputTokens,
			Output:        out.Usage.OutputTokens,
			CacheRead:     out.Usage.CacheReadInputTokens,
			CacheCreation: out.Usage.CacheCreationInputTokens,
			Model:         c.model,
			CostUSD:       out.TotalCostUSD,
		}
		var most int64 = -1
		for name, m := range out.ModelUsage {
			if m.OutputTokens > most {
				resp.Usage.Model, most = name, m.OutputTokens
			}
		}
	}
	return resp, nil
}
