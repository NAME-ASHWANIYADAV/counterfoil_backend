// The AI service. One place holds the provider client, the model choice,
// the tool-calling loop and the guard rails; every surface that wants a
// model goes through here, and every call leaves a model.call receipt.
//
// Placement doctrine, unchanged: the model READS and DRAFTS. It reaches
// real application data only through typed, server-defined tools; it
// cannot name a URL, decide an approval, move money or close a clock.
// Words cannot decide — tools that change anything only STAGE work that
// a named person confirms.
//
// Provider: Anthropic Claude, through the official Go SDK
// (CFOIL_AI_API_KEY, or ANTHROPIC_API_KEY). The key is read from the
// environment server-side, sent in a request header by the SDK, and never
// appears in a URL, a log line, a template or a receipt. Default model:
// Claude Haiku 5.5 at low effort — the cheapest current model, which is
// enough for reading, drafting and typed tool calls; CFOIL_AI_MODEL
// overrides it. See README "Where the AI is".
package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"counterfoil/internal/core"
)

// ---------------------------------------------------------------- client

type AIClient struct {
	app      *App
	model    string // primary, e.g. claude-haiku-5-5
	fallback string // tried once on 429/5xx/transport failure; "" disables
	effort   anthropic.OutputConfigEffort
	client   anthropic.Client
}

// NewAIClient returns nil when no key is configured — the caller shows
// rules-only surfaces and says so. Nothing here pretends.
func NewAIClient(a *App) *AIClient {
	// Only the product's own key enables it: a stray ANTHROPIC_API_KEY in
	// the server's environment (a developer's, say) is never borrowed.
	key := os.Getenv("CFOIL_AI_API_KEY")
	if key == "" {
		return nil
	}
	opts := []option.RequestOption{option.WithAPIKey(key), option.WithRequestTimeout(60 * time.Second)}
	if u := os.Getenv("CFOIL_ANTHROPIC_BASE_URL"); u != "" {
		opts = append(opts, option.WithBaseURL(u))
	}
	return newAIClient(a, envOr("CFOIL_AI_MODEL", "claude-haiku-5-5"), os.Getenv("CFOIL_AI_MODEL_FALLBACK"),
		anthropic.OutputConfigEffort(envOr("CFOIL_AI_EFFORT", "low")), opts...)
}

func newAIClient(a *App, model, fallback string, effort anthropic.OutputConfigEffort, opts ...option.RequestOption) *AIClient {
	return &AIClient{app: a, model: model, fallback: fallback, effort: effort, client: anthropic.NewClient(opts...)}
}

func (ai *AIClient) Model() string { return ai.model }

// ---------------------------------------------------------------- tools

// AIParam describes one argument of a tool. Types are the JSON ones the
// validator can actually check: string, number, boolean.
type AIParam struct {
	Type string
	Desc string
	Enum []string
}

// AITool is a typed, server-defined operation the model may request.
// Run executes real application code; its result — success or error —
// is what the model sees. Results are never fabricated: an error runs
// back into the loop as an error, marked so in the step log.
type AITool struct {
	Name     string
	Desc     string
	Params   map[string]AIParam
	Required []string
	Run      func(args map[string]any) (map[string]any, error)
}

// AgentStep is one line of the honest execution log: what actually ran,
// in order, with its outcome. The interface shows these — and only these.
type AgentStep struct {
	Kind   string // "model" | "tool"
	Name   string // model name, or tool name
	Detail string // compact, non-sensitive summary
	OK     bool
	Ms     int64
}

// validateArgs checks a model-proposed argument map against the tool's
// declared schema before anything runs: required present, no unknown
// names, JSON types right, enums respected. The error text goes back to
// the model as a tool error so it can correct itself.
func validateArgs(t AITool, args map[string]any) error {
	for _, req := range t.Required {
		if _, ok := args[req]; !ok {
			return fmt.Errorf("missing required argument %q", req)
		}
	}
	for k, v := range args {
		spec, ok := t.Params[k]
		if !ok {
			return fmt.Errorf("unknown argument %q", k)
		}
		switch spec.Type {
		case "string":
			s, ok := v.(string)
			if !ok {
				return fmt.Errorf("argument %q must be a string", k)
			}
			if len(spec.Enum) > 0 {
				found := false
				for _, e := range spec.Enum {
					if e == s {
						found = true
					}
				}
				if !found {
					return fmt.Errorf("argument %q must be one of %s", k, strings.Join(spec.Enum, ", "))
				}
			}
		case "number":
			if _, ok := v.(float64); !ok {
				return fmt.Errorf("argument %q must be a number", k)
			}
		case "boolean":
			if _, ok := v.(bool); !ok {
				return fmt.Errorf("argument %q must be a boolean", k)
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------- Claude wire

func toolsOf(tools []AITool) []anthropic.ToolUnionParam {
	var out []anthropic.ToolUnionParam
	for _, t := range tools {
		props := map[string]any{}
		for name, p := range t.Params {
			prop := map[string]any{"type": p.Type, "description": p.Desc}
			if len(p.Enum) > 0 {
				prop["enum"] = p.Enum
			}
			props[name] = prop
		}
		tp := anthropic.ToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Desc),
			InputSchema: anthropic.ToolInputSchemaParam{Properties: props, Required: t.Required},
		}
		out = append(out, anthropic.ToolUnionParam{OfTool: &tp})
	}
	return out
}

var errRetriable = errors.New("retriable")

// create performs one Messages call against the given model. Rate limits,
// 5xx/overload and transport failures are marked retriable for the single
// fallback; 4xx reasons are surfaced (they never contain our key).
func (ai *AIClient) create(model string, params anthropic.MessageNewParams) (*anthropic.Message, error) {
	params.Model = anthropic.Model(model)
	if params.MaxTokens == 0 {
		params.MaxTokens = 4096
	}
	if ai.effort != "" {
		params.OutputConfig.Effort = ai.effort
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	msg, err := ai.client.Messages.New(ctx, params)
	if err != nil {
		var apierr *anthropic.Error
		if errors.As(err, &apierr) {
			if apierr.StatusCode == 429 || apierr.StatusCode >= 500 {
				return nil, fmt.Errorf("%w: model API status %d", errRetriable, apierr.StatusCode)
			}
			return nil, fmt.Errorf("model API status %d", apierr.StatusCode)
		}
		return nil, fmt.Errorf("%w: %v", errRetriable, err)
	}
	return msg, nil
}

// callMetered tries the primary model, falls back once on rate limits,
// 5xx or transport errors, and receipts whichever call succeeded. Every
// model call in the product goes through here — the dashboard's spend
// figure is the sum of these receipts, not an estimate.
func (ai *AIClient) callMetered(purpose string, params anthropic.MessageNewParams) (*anthropic.Message, error) {
	model := ai.model
	msg, err := ai.create(model, params)
	if err != nil && errors.Is(err, errRetriable) && ai.fallback != "" && ai.fallback != ai.model {
		model = ai.fallback
		msg, err = ai.create(model, params)
	}
	if err != nil {
		return nil, err
	}
	// Receipt first, refusal or not: a declined call is still billed.
	if ai.app != nil {
		_ = ai.app.emit(core.Receipt{
			Action: "model.call", ActorType: "agent", ActorID: "ai-service",
			Data: map[string]any{"provider": "anthropic", "model": string(msg.Model),
				"tokens":        float64(msg.Usage.InputTokens + msg.Usage.OutputTokens),
				"input_tokens":  float64(msg.Usage.InputTokens),
				"output_tokens": float64(msg.Usage.OutputTokens),
				"stop_reason":   string(msg.StopReason), "purpose": purpose},
		})
	}
	if msg.StopReason == anthropic.StopReasonRefusal {
		return nil, fmt.Errorf("the model declined this request")
	}
	return msg, nil
}

func textOf(msg *anthropic.Message) string {
	var sb strings.Builder
	for _, block := range msg.Content {
		if t, ok := block.AsAny().(anthropic.TextBlock); ok {
			sb.WriteString(t.Text)
		}
	}
	return strings.TrimSpace(sb.String())
}

func system(text string) []anthropic.TextBlockParam {
	return []anthropic.TextBlockParam{{Text: text}}
}

// ---------------------------------------------------------------- agent loop

// maxToolFailures aborts a loop where the model keeps proposing invalid
// or failing calls instead of correcting course.
const maxToolFailures = 3

// AIMsg is one prior turn of context, provider-neutral.
type AIMsg struct {
	Role string // "user" | "model"
	Text string
}

// RunAgent is the real tool-calling loop: user request → model reasoning
// → tool selection → backend execution → result processing → final
// response. Tools execute serially, one at a time, in the order the
// model asks — never speculatively, never twice for one ask — and every
// execution lands in the step log exactly as it went.
func (ai *AIClient) RunAgent(purpose, sys string, history []AIMsg, userMsg string, tools []AITool, maxIters int) (final string, steps []AgentStep, err error) {
	byName := map[string]AITool{}
	for _, t := range tools {
		byName[t.Name] = t
	}
	messages := messagesOf(append(append([]AIMsg{}, history...), AIMsg{Role: "user", Text: userMsg}))
	params := anthropic.MessageNewParams{System: system(sys), Tools: toolsOf(tools)}
	failures := 0
	for iter := 0; iter < maxIters; iter++ {
		params.Messages = messages
		t0 := time.Now()
		msg, err := ai.callMetered(purpose, params)
		if err != nil {
			steps = append(steps, AgentStep{Kind: "model", Name: ai.model, Detail: err.Error(), OK: false, Ms: time.Since(t0).Milliseconds()})
			return "", steps, err
		}
		steps = append(steps, AgentStep{Kind: "model", Name: string(msg.Model), OK: true, Ms: time.Since(t0).Milliseconds()})

		if msg.StopReason != anthropic.StopReasonToolUse {
			out := textOf(msg)
			if out == "" {
				return "", steps, fmt.Errorf("model returned an empty answer")
			}
			return out, steps, nil
		}

		// Append the assistant turn as received, then execute each
		// requested tool for real, all results in one user turn.
		messages = append(messages, msg.ToParam())
		var results []anthropic.ContentBlockParamUnion
		for _, block := range msg.Content {
			use, ok := block.AsAny().(anthropic.ToolUseBlock)
			if !ok {
				continue
			}
			args := map[string]any{}
			if raw := use.JSON.Input.Raw(); raw != "" {
				if err := json.Unmarshal([]byte(raw), &args); err != nil {
					args = nil
				}
			}
			var result map[string]any
			var good bool
			if args == nil {
				steps = append(steps, AgentStep{Kind: "tool", Name: use.Name, Detail: "refused: arguments were not valid JSON"})
				result, good = map[string]any{"error": "arguments were not valid JSON"}, false
			} else {
				result, good = ai.execTool(byName, use.Name, args, &steps)
			}
			if !good {
				failures++
				if failures >= maxToolFailures {
					return "", steps, fmt.Errorf("the model could not use the tools correctly (%d failed calls)", failures)
				}
			}
			b, _ := json.Marshal(result)
			results = append(results, anthropic.NewToolResultBlock(use.ID, string(b), !good))
		}
		messages = append(messages, anthropic.NewUserMessage(results...))
	}
	return "", steps, fmt.Errorf("tool loop did not settle in %d turns", maxIters)
}

// messagesOf turns provider-neutral turns into Claude messages: it starts
// on a user turn and merges consecutive same-role turns, as the API needs.
func messagesOf(turns []AIMsg) []anthropic.MessageParam {
	for len(turns) > 0 && turns[0].Role != "user" {
		turns = turns[1:]
	}
	var merged []AIMsg
	for _, m := range turns {
		if n := len(merged); n > 0 && merged[n-1].Role == m.Role {
			merged[n-1].Text += "\n\n" + m.Text
			continue
		}
		merged = append(merged, m)
	}
	var out []anthropic.MessageParam
	for _, m := range merged {
		if m.Role == "user" {
			out = append(out, anthropic.NewUserMessage(anthropic.NewTextBlock(m.Text)))
		} else {
			out = append(out, anthropic.NewAssistantMessage(anthropic.NewTextBlock(m.Text)))
		}
	}
	return out
}

// execTool validates and runs one model-proposed call. The returned map
// is what the model sees; ok=false counts toward the failure budget.
func (ai *AIClient) execTool(byName map[string]AITool, name string, args map[string]any, steps *[]AgentStep) (map[string]any, bool) {
	t0 := time.Now()
	tool, known := byName[name]
	if !known {
		*steps = append(*steps, AgentStep{Kind: "tool", Name: name, Detail: "refused: no such tool", Ms: time.Since(t0).Milliseconds()})
		return map[string]any{"error": "no such tool"}, false
	}
	if err := validateArgs(tool, args); err != nil {
		*steps = append(*steps, AgentStep{Kind: "tool", Name: name, Detail: "refused: " + err.Error(), Ms: time.Since(t0).Milliseconds()})
		return map[string]any{"error": err.Error()}, false
	}
	result, err := tool.Run(args)
	if err != nil {
		*steps = append(*steps, AgentStep{Kind: "tool", Name: name, Detail: "failed: " + err.Error(), Ms: time.Since(t0).Milliseconds()})
		return map[string]any{"error": err.Error()}, false
	}
	*steps = append(*steps, AgentStep{Kind: "tool", Name: name, Detail: summarize(args, result), OK: true, Ms: time.Since(t0).Milliseconds()})
	if result == nil {
		result = map[string]any{}
	}
	return result, true
}

// summarize renders a short, non-sensitive line for the step log.
func summarize(args, result map[string]any) string {
	var bits []string
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := fmt.Sprint(args[k])
		if len(v) > 40 {
			v = v[:40] + "…"
		}
		bits = append(bits, k+"="+v)
	}
	line := strings.Join(bits, " ")
	if s, ok := result["summary"].(string); ok && s != "" {
		if line != "" {
			line += " → "
		}
		line += s
		if len(line) > 90 {
			line = line[:90] + "…"
		}
	}
	return line
}

// GenerateText is the one-shot drafting call (no tools): used for the
// intake acknowledgement and other read-and-draft work.
func (ai *AIClient) GenerateText(purpose, sys, user string) (string, error) {
	msg, err := ai.callMetered(purpose, anthropic.MessageNewParams{
		System:   system(sys),
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(user))},
	})
	if err != nil {
		return "", err
	}
	out := textOf(msg)
	if out == "" {
		return "", fmt.Errorf("model returned an empty answer")
	}
	return out, nil
}

// GenerateJSON asks for schema-constrained JSON (structured outputs) and
// returns the parsed object. Used where the answer must be typed — e.g.
// the in-doubt draft's recommendation enum.
func (ai *AIClient) GenerateJSON(purpose, sys, user string, schema map[string]any) (map[string]any, error) {
	params := anthropic.MessageNewParams{
		System:   system(sys),
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(user))},
	}
	params.OutputConfig.Format = anthropic.JSONOutputFormatParam{Schema: jsonSchema(schema)}
	msg, err := ai.callMetered(purpose, params)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(textOf(msg)), &out); err != nil {
		return nil, fmt.Errorf("model output was not the requested JSON: %v", err)
	}
	return out, nil
}

// jsonSchema normalises a schema to standard JSON Schema: lower-case
// types, and every object closed (additionalProperties: false), as
// structured outputs require.
func jsonSchema(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		switch k {
		case "type":
			if s, ok := v.(string); ok {
				v = strings.ToLower(s)
			}
		case "properties":
			if props, ok := v.(map[string]any); ok {
				np := map[string]any{}
				for name, p := range props {
					if pm, ok := p.(map[string]any); ok {
						np[name] = jsonSchema(pm)
					} else {
						np[name] = p
					}
				}
				v = np
			}
		case "items":
			if im, ok := v.(map[string]any); ok {
				v = jsonSchema(im)
			}
		}
		out[k] = v
	}
	if out["type"] == "object" {
		out["additionalProperties"] = false
	}
	return out
}

// HistoryFromChat converts recent chat into model turns (text only;
// cards and system notes stay out). The last few messages are enough
// context without shipping the whole transcript on every send.
func HistoryFromChat(msgs []ChatMsg, limit int) []AIMsg {
	if len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	var out []AIMsg
	for _, m := range msgs {
		role := "user"
		if m.From == "counterfoil" {
			role = "model"
		}
		if strings.TrimSpace(m.Text) == "" {
			continue
		}
		out = append(out, AIMsg{Role: role, Text: m.Text})
	}
	// Claude needs the first turn to be a user turn.
	for len(out) > 0 && out[0].Role != "user" {
		out = out[1:]
	}
	return out
}
