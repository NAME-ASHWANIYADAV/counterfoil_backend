package kernel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

func TestValidateArgs(t *testing.T) {
	tool := AITool{
		Name: "t",
		Params: map[string]AIParam{
			"q":    {Type: "string"},
			"n":    {Type: "number"},
			"flag": {Type: "boolean"},
			"mode": {Type: "string", Enum: []string{"a", "b"}},
		},
		Required: []string{"q"},
	}
	cases := []struct {
		name string
		args map[string]any
		ok   bool
	}{
		{"all good", map[string]any{"q": "x", "n": float64(3), "flag": true, "mode": "a"}, true},
		{"missing required", map[string]any{"n": float64(1)}, false},
		{"unknown arg", map[string]any{"q": "x", "zzz": "y"}, false},
		{"wrong type string", map[string]any{"q": float64(1)}, false},
		{"wrong type number", map[string]any{"q": "x", "n": "three"}, false},
		{"wrong type bool", map[string]any{"q": "x", "flag": "yes"}, false},
		{"enum violation", map[string]any{"q": "x", "mode": "c"}, false},
		{"optional omitted", map[string]any{"q": "x"}, true},
	}
	for _, c := range cases {
		err := validateArgs(tool, c.args)
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// claudeMsg builds a Messages API response body.
func claudeMsg(stop string, content ...map[string]any) map[string]any {
	return map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-haiku-5-5",
		"stop_reason": stop, "content": content,
		"usage": map[string]any{"input_tokens": 7, "output_tokens": 3}}
}

func testClient(url, model, fallback string) *AIClient {
	return newAIClient(nil, model, fallback, "low",
		option.WithAPIKey("test-key"), option.WithBaseURL(url), option.WithMaxRetries(0))
}

// A scripted provider: first turn asks for a tool (with one bad call the
// loop must refuse and report back), second turn answers in text. The
// loop must run the real tool exactly once, log every step honestly and
// return the grounded answer.
func TestRunAgentToolLoop(t *testing.T) {
	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Header.Get("x-api-key") != "test-key" && r.Header.Get("Authorization") != "Bearer test-key") || r.URL.Path != "/v1/messages" {
			http.Error(w, "no key", 401)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if oc, _ := req["output_config"].(map[string]any); oc["effort"] != "low" {
			t.Errorf("effort not sent: %v", req["output_config"])
		}
		turn++
		w.Header().Set("Content-Type", "application/json")
		switch turn {
		case 1: // one invalid call (unknown tool) and one valid call
			_ = json.NewEncoder(w).Encode(claudeMsg("tool_use",
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "no_such_tool", "input": map[string]any{}},
				map[string]any{"type": "tool_use", "id": "tu_2", "name": "get_policy", "input": map[string]any{"query": "notice"}},
			))
		default: // the model must have been shown both results; now it answers
			msgs, _ := req["messages"].([]any)
			last, _ := msgs[len(msgs)-1].(map[string]any)
			parts, _ := last["content"].([]any)
			if len(parts) != 2 {
				t.Errorf("expected 2 tool_result blocks, got %d", len(parts))
			}
			_ = json.NewEncoder(w).Encode(claudeMsg("end_turn",
				map[string]any{"type": "text", "text": "Your notice period is 60 days (HR Policy s.9)."}))
		}
	}))
	defer srv.Close()

	ran := 0
	ai := testClient(srv.URL, "test-model", "")
	tools := []AITool{{
		Name:     "get_policy",
		Desc:     "look up policy",
		Params:   map[string]AIParam{"query": {Type: "string"}},
		Required: []string{"query"},
		Run: func(args map[string]any) (map[string]any, error) {
			ran++
			if args["query"] != "notice" {
				t.Errorf("args = %v", args)
			}
			return map[string]any{"answer": "60 days", "cite": "HR Policy s.9"}, nil
		},
	}}
	final, steps, err := ai.RunAgent("test", "system", nil, "what is my notice period?", tools, 4)
	if err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Fatalf("tool ran %d times, want exactly 1", ran)
	}
	if final == "" {
		t.Fatal("no final text")
	}
	var kinds []string
	for _, s := range steps {
		kinds = append(kinds, s.Kind+":"+s.Name)
	}
	if len(steps) != 4 || steps[1].OK || !steps[2].OK {
		t.Fatalf("steps wrong: %v", kinds)
	}
}

// A provider that never settles must be cut off by the iteration cap,
// not loop forever.
func TestRunAgentIterationCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(claudeMsg("tool_use",
			map[string]any{"type": "tool_use", "id": "tu_1", "name": "ping", "input": map[string]any{}}))
	}))
	defer srv.Close()
	ai := testClient(srv.URL, "m", "")
	calls := 0
	tools := []AITool{{Name: "ping", Desc: "d", Run: func(map[string]any) (map[string]any, error) {
		calls++
		return map[string]any{"pong": true}, nil
	}}}
	_, _, err := ai.RunAgent("test", "sys", nil, "go", tools, 3)
	if err == nil {
		t.Fatal("expected an error from the iteration cap")
	}
	if calls != 3 {
		t.Fatalf("tool ran %d times, want 3 (once per capped turn)", calls)
	}
}

// The fallback model is tried exactly once, on retriable failures only.
func TestFallbackModel(t *testing.T) {
	var models []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		models = append(models, fmt.Sprint(req["model"]))
		if len(models) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(529)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(claudeMsg("end_turn", map[string]any{"type": "text", "text": "ok"}))
	}))
	defer srv.Close()
	ai := testClient(srv.URL, "primary", "backup")
	out, err := ai.GenerateText("test", "sys", "hi")
	if err != nil || out != "ok" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if len(models) != 2 || models[0] != "primary" || models[1] != "backup" {
		t.Fatalf("models hit: %v", models)
	}
}

// GenerateJSON sends a closed, lower-cased JSON Schema as structured output.
func TestGenerateJSONSchema(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		oc, _ := req["output_config"].(map[string]any)
		f, _ := oc["format"].(map[string]any)
		sc, _ := f["schema"].(map[string]any)
		if f["type"] != "json_schema" || sc["type"] != "object" || sc["additionalProperties"] != false {
			t.Errorf("format = %v", f)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(claudeMsg("end_turn", map[string]any{"type": "text", "text": `{"recommended_resolution":"retry"}`}))
	}))
	defer srv.Close()
	out, err := testClient(srv.URL, "m", "").GenerateJSON("t", "s", "u", map[string]any{
		"type":       "OBJECT",
		"properties": map[string]any{"recommended_resolution": map[string]any{"type": "STRING", "enum": []string{"retry"}}},
		"required":   []string{"recommended_resolution"},
	})
	if err != nil || out["recommended_resolution"] != "retry" {
		t.Fatalf("out=%v err=%v", out, err)
	}
}

// A question about notice is never a tender; a statement is.
func TestParseIntakeQuestionsAreNotTenders(t *testing.T) {
	r := &Router{}
	cases := []struct {
		text string
		res  bool
	}{
		{"What is my notice period?", false},
		{"what is my notice period", false},
		{"Does my leave balance pay out when I am leaving?", false},
		{"Can I resign over chat?", false},
		{"I wish to resign, my last working day should be 2026-12-30", true},
		{"I quit.", true},
		{"i am leaving on 30 December 2026", true},
		{"I hereby give notice effective 2026-12-30", true},
	}
	for _, c := range cases {
		got, _ := r.ParseIntake(c.text)
		if got != c.res {
			t.Errorf("%q: intake=%v, want %v", c.text, got, c.res)
		}
	}
}

// A US-style date keeps its comma ("January 22, 2027"), and "putting
// down my papers" is a tender in Indian English, as is a "last day".
func TestParseIntakeCommaDateAndPapers(t *testing.T) {
	r := &Router{}
	cases := []struct {
		text string
		res  bool
		lwd  string
	}{
		{"I resign, my last working day is January 22, 2027.", true, "2027-01-22"},
		{"I am resigning with effect from January 22, 2027", true, "2027-01-22"},
		{"I'm putting down my papers today.", true, ""},
		{"I am putting down my papers, last working day 8 Jan 2027.", true, "2027-01-08"},
		{"I am serving notice from today", true, ""},
		{"My last day will be 2027-01-29.", true, "2027-01-29"},
		{"When is my last day?", false, ""},
	}
	for _, c := range cases {
		got, lwd := r.ParseIntake(c.text)
		if got != c.res || (c.lwd != "" && lwd != c.lwd) {
			t.Errorf("%q: intake=%v lwd=%q, want %v %q", c.text, got, lwd, c.res, c.lwd)
		}
	}
}
