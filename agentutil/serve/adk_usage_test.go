package serve

import (
	"context"
	"iter"
	"testing"

	"github.com/a2aproject/a2a-go/a2a"
	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
	"google.golang.org/adk/model"
	"google.golang.org/adk/runner"
	"google.golang.org/adk/session"
	"google.golang.org/adk/tool"
	"google.golang.org/adk/tool/functiontool"
	"google.golang.org/genai"

	"helpdesk/agentutil"
)

// These tests run the REAL ADK runner and LLM agent, with a fake model that reports usage the way a provider does, and feed every
// event it produces through the callback. The callback tests above build events by hand; this is what shows that the events ADK
// really makes carry the usage and the model's role, in the shape the callback counts. If ADK stopped copying the response's usage
// onto its events, every run would record "usage not reported" and nothing else would fail.

// fakeLLM is a model: the first call answers with a tool call, the second with the answer, each reporting usage. In streaming mode
// each answer arrives as chunks (marked partial, repeating the running usage) before the complete response.
type fakeLLM struct{ calls int }

func (f *fakeLLM) Name() string { return "fake-model" }

func usage(in, out int32) *genai.GenerateContentResponseUsageMetadata {
	return &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: in, CandidatesTokenCount: out, TotalTokenCount: in + out}
}

func (f *fakeLLM) GenerateContent(_ context.Context, _ *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	n := f.calls
	f.calls++
	return func(yield func(*model.LLMResponse, error) bool) {
		if n == 0 { // asks for a tool
			yield(&model.LLMResponse{
				Content:       &genai.Content{Role: "model", Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "lookup", Args: map[string]any{"q": "x"}}}}},
				UsageMetadata: usage(1000, 40), FinishReason: genai.FinishReasonStop,
			}, nil)
			return
		}
		if stream {
			for _, chunk := range []string{"There ", "are 12 ", "connections."} {
				if !yield(&model.LLMResponse{
					Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: chunk}}}, Partial: true, UsageMetadata: usage(1400, 20),
				}, nil) {
					return
				}
			}
		}
		yield(&model.LLMResponse{
			Content:       &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "There are 12 connections."}}},
			UsageMetadata: usage(1400, 20), TurnComplete: true, FinishReason: genai.FinishReasonStop,
		}, nil)
	}
}

// runThroughADK runs one request through the real runner and returns the artifact the callback built for the final response.
func runThroughADK(t *testing.T, mode agent.StreamingMode, cfg agentutil.Config) *a2a.Artifact {
	t.Helper()
	type args struct {
		Q string `json:"q,omitempty"`
	}
	lookup, err := functiontool.New(functiontool.Config{Name: "lookup", Description: "looks something up"},
		func(_ agent.ToolContext, _ args) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	if err != nil {
		t.Fatal(err)
	}
	a, err := llmagent.New(llmagent.Config{Name: "usage_test_agent", Description: "d", Model: &fakeLLM{}, Instruction: "answer", Tools: []tool.Tool{lookup}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := runner.New(runner.Config{AppName: "usage_test", Agent: a, SessionService: session.InMemoryService(), AutoCreateSession: true})
	if err != nil {
		t.Fatal(err)
	}

	before, after := newToolCallCallbacks(cfg)
	ctx, _ := before(context.Background(), nil)
	execCtx := mockExecutorContext{ctx}

	var final *a2a.Artifact
	events := 0
	for ev, err := range r.Run(ctx, "u", "s", &genai.Content{Role: "user", Parts: []*genai.Part{{Text: "how many connections?"}}}, agent.RunConfig{StreamingMode: mode}) {
		if err != nil {
			t.Fatalf("the real runner failed: %v", err)
		}
		events++
		artifact := &a2a.Artifact{ID: a2a.NewArtifactID()}
		if err := after(execCtx, ev, &a2a.TaskArtifactUpdateEvent{Artifact: artifact}); err != nil {
			t.Fatal(err)
		}
		if ev.IsFinalResponse() {
			final = artifact
		}
	}
	if final == nil || events == 0 {
		t.Fatalf("the runner produced %d events and no final response", events)
	}
	return final
}

func TestRealADK_TheEventsItMakesCarryTheUsageTheCallbackCounts(t *testing.T) {
	cfg := agentutil.Config{ModelVendor: "fake", ModelName: "fake-model"}
	for name, mode := range map[string]agent.StreamingMode{"not streaming": agent.StreamingModeNone, "streaming": agent.StreamingModeSSE} {
		t.Run(name, func(t *testing.T) {
			got := usageOf(t, runThroughADK(t, mode, cfg))
			if got == nil {
				t.Fatal("no run_usage part on the final response")
			}
			// Two model responses (the tool call and the answer), each billed once: not once per streamed chunk.
			if got["llm_calls"] != int64(2) || got["input_tokens"] != int64(2400) || got["output_tokens"] != int64(60) || got["usage_reported"] != true {
				t.Errorf("usage = %v, want 2 calls, 2400 in, 60 out, reported", got)
			}
			if got["model_name"] != "fake-model" || got["model_vendor"] != "fake" {
				t.Errorf("the model = %v / %v", got["model_vendor"], got["model_name"])
			}
		})
	}
}
