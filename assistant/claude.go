package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultModel is used when the admin hasn't picked one.
const DefaultModel = "claude-sonnet-5-5"

// Claude calls the Anthropic Messages API.
type Claude struct {
	APIKey  string
	Model   string
	BaseURL string // default https://api.anthropic.com
	HTTP    *http.Client
}

// Block is one content block of a message. Fields are kept raw so blocks the
// plugin doesn't know (server tool results, thinking) round-trip unchanged.
type Block = map[string]any

// Message is one turn sent to the API.
type Message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type apiResponse struct {
	Content    []Block `json:"content"`
	StopReason string  `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Claude) base() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return "https://api.anthropic.com"
}

func (c *Claude) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 3 * time.Minute}
}

// friendlyAPIError turns the API's errors into something a Silo user can act on.
func friendlyAPIError(status int, typ, msg string) error {
	switch {
	case status == http.StatusUnauthorized:
		return errors.New("the Claude API key was refused: check it in the plugin's settings")
	case status == http.StatusForbidden:
		return fmt.Errorf("the Claude API key isn't allowed to do this: %s", msg)
	case status == http.StatusNotFound && strings.Contains(strings.ToLower(msg), "model"):
		return fmt.Errorf("the model isn't available to this API key: %s", msg)
	case status == http.StatusTooManyRequests:
		return errors.New("Claude API rate limit reached, try again in a minute")
	case status == http.StatusBadRequest && strings.Contains(strings.ToLower(msg), "credit"):
		return errors.New("your Anthropic account is out of credit: add some at console.anthropic.com")
	case status == 529 || typ == "overloaded_error":
		return errors.New("Claude is busy right now, try again shortly")
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	return fmt.Errorf("Claude API error (%d): %s", status, msg)
}

func (c *Claude) create(ctx context.Context, req map[string]any) (*apiResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*2) * time.Second):
			}
		}
		hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/v1/messages", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		hr.Header.Set("x-api-key", strings.TrimSpace(c.APIKey))
		hr.Header.Set("anthropic-version", "2023-06-01")
		hr.Header.Set("content-type", "application/json")
		res, err := c.client().Do(hr)
		if err != nil {
			lastErr = fmt.Errorf("couldn't reach the Claude API: %w", err)
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(res.Body, 16<<20))
		res.Body.Close()
		var out apiResponse
		_ = json.Unmarshal(data, &out)
		if res.StatusCode >= 300 {
			typ, msg := "", ""
			if out.Error != nil {
				typ, msg = out.Error.Type, out.Error.Message
			}
			lastErr = friendlyAPIError(res.StatusCode, typ, msg)
			if res.StatusCode == 529 || res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
				continue
			}
			return nil, lastErr
		}
		return &out, nil
	}
	return nil, lastErr
}

// Tool is a client tool the assistant can call.
type Tool struct {
	Name        string
	Description string
	Schema      map[string]any
	// Run executes the tool and returns JSON-able output. Errors are passed
	// back to the model as tool errors, not fatal.
	Run func(ctx context.Context, input json.RawMessage) (any, error)
	// Status is the progress line shown while the tool runs.
	Status string
}

// Conversation runs one assistant turn: model calls, tool calls, until a
// final answer.
type Conversation struct {
	Claude    *Claude
	System    string
	Tools     []Tool
	WebSearch bool
	MaxTokens int
	MaxSteps  int
	// Progress receives a short status line as work happens.
	Progress func(string)
}

// Result is the assistant's answer.
type Result struct {
	Text         string
	InputTokens  int
	OutputTokens int
}

// Run answers the last user message in history.
func (cv *Conversation) Run(ctx context.Context, history []Message) (*Result, error) {
	if strings.TrimSpace(cv.Claude.APIKey) == "" {
		return nil, errors.New("add your Claude API key in the plugin's settings (from console.anthropic.com)")
	}
	model := cv.Claude.Model
	if model == "" {
		model = DefaultModel
	}
	maxTokens := cv.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 2048
	}
	maxSteps := cv.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 8
	}
	byName := map[string]Tool{}
	var tools []any
	for _, t := range cv.Tools {
		byName[t.Name] = t
		tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "input_schema": t.Schema})
	}
	if cv.WebSearch {
		tools = append(tools, map[string]any{"type": "web_search_20250305", "name": "web_search", "max_uses": 3})
	}
	msgs := append([]Message(nil), history...)
	res := &Result{}
	progress := func(s string) {
		if cv.Progress != nil {
			cv.Progress(s)
		}
	}
	for step := 0; step < maxSteps; step++ {
		progress("Thinking…")
		req := map[string]any{
			"model":      model,
			"max_tokens": maxTokens,
			"system":     cv.System,
			"messages":   msgs,
		}
		if len(tools) > 0 {
			req["tools"] = tools
		}
		out, err := cv.Claude.create(ctx, req)
		if err != nil {
			return nil, err
		}
		res.InputTokens += out.Usage.InputTokens
		res.OutputTokens += out.Usage.OutputTokens
		var text strings.Builder
		var uses []Block
		for _, b := range out.Content {
			switch b["type"] {
			case "text":
				if s, _ := b["text"].(string); s != "" {
					text.WriteString(s)
				}
			case "tool_use":
				uses = append(uses, b)
			case "server_tool_use":
				progress("Searching the web…")
			}
		}
		switch out.StopReason {
		case "tool_use":
			if len(uses) == 0 {
				res.Text = text.String()
				return res, nil
			}
			msgs = append(msgs, Message{Role: "assistant", Content: out.Content})
			var results []Block
			for _, u := range uses {
				id, _ := u["id"].(string)
				name, _ := u["name"].(string)
				raw, _ := json.Marshal(u["input"])
				t, ok := byName[name]
				var content string
				isErr := false
				if !ok {
					content, isErr = "unknown tool "+name, true
				} else {
					if t.Status != "" {
						progress(t.Status)
					}
					v, err := t.Run(ctx, raw)
					if err != nil {
						content, isErr = err.Error(), true
					} else {
						bs, _ := json.Marshal(v)
						content = string(bs)
					}
				}
				r := Block{"type": "tool_result", "tool_use_id": id, "content": content}
				if isErr {
					r["is_error"] = true
				}
				results = append(results, r)
			}
			msgs = append(msgs, Message{Role: "user", Content: results})
		case "pause_turn":
			// A server tool (web search) paused a long turn: send it back to continue.
			msgs = append(msgs, Message{Role: "assistant", Content: out.Content})
		default:
			res.Text = strings.TrimSpace(text.String())
			if res.Text == "" {
				res.Text = "Sorry, I couldn't come up with an answer to that."
			}
			if out.StopReason == "max_tokens" {
				res.Text += "\n\n_(Answer cut short.)_"
			}
			return res, nil
		}
	}
	return nil, errors.New("that took too many steps, try asking something narrower")
}
