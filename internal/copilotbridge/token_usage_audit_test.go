package copilotbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The measured fixture has inclusive per-model inputTokens, matching the
// aggregate input+cache counters. Losing tokenDetails must not count cache twice.
func TestUsageFallbackDoesNotDoubleCountCachedInput(t *testing.T) {
	var ev cliEvent
	raw := `{"type":"session.usage_checkpoint","data":{"accountingSnapshot":{"providerModelMetrics":[{"modelId":"gpt-6.1-sol","metrics":{"usage":{"inputTokens":13963,"outputTokens":7,"cacheReadTokens":0,"cacheWriteTokens":13960,"reasoningTokens":3}}}]}}}`
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	var u Usage
	ev.applyUsage(&u)
	if u.PromptTokens != 13963 || u.CachedWrite != 13960 || u.CompletionTokens != 7 || u.ReasoningTokens != 3 {
		t.Fatalf("usage=%+v", u)
	}
}

func TestUsageKeepsReasoningSubsetWithPrimaryTokenCounters(t *testing.T) {
	var ev cliEvent
	raw := `{"type":"session.usage_checkpoint","data":{"accountingSnapshot":{"tokenDetails":{"input":{"tokenCount":10},"cache_read":{"tokenCount":90},"output":{"tokenCount":20}},"providerModelMetrics":[{"modelId":"m","metrics":{"usage":{"inputTokens":100,"outputTokens":20,"cacheReadTokens":90,"reasoningTokens":15}}}]}}}`
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	var u Usage
	ev.applyUsage(&u)
	if u.PromptTokens != 100 || u.CompletionTokens != 20 || u.CachedRead != 90 || u.ReasoningTokens != 15 {
		t.Fatalf("usage=%+v", u)
	}
	// Snapshots replace counters, rather than being billed again at every event.
	ev.applyUsage(&u)
	if u.PromptTokens != 100 || u.CompletionTokens != 20 || u.ReasoningTokens != 15 {
		t.Fatalf("checkpoint counted twice: %+v", u)
	}
}

func TestUsageFallbackIncludesEveryReportedModel(t *testing.T) {
	var ev cliEvent
	raw := `{"type":"session.usage_checkpoint","data":{"accountingSnapshot":{"providerModelMetrics":[{"modelId":"a","metrics":{"usage":{"inputTokens":100,"outputTokens":20,"cacheReadTokens":60,"reasoningTokens":8}}},{"modelId":"b","metrics":{"usage":{"inputTokens":200,"outputTokens":30,"cacheReadTokens":70,"cacheWriteTokens":10,"reasoningTokens":9}}}]}}}`
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	var u Usage
	ev.applyUsage(&u)
	if u.PromptTokens != 300 || u.CachedRead != 130 || u.CachedWrite != 10 || u.CompletionTokens != 50 || u.ReasoningTokens != 17 {
		t.Fatalf("usage=%+v", u)
	}
}

type alreadyStartedExec struct {
	plain     int
	usage     Usage
	emit      bool
	preflight bool
}

func (f *alreadyStartedExec) Run(context.Context, string, string, func(string) error) (Result, error) {
	f.plain++
	return Result{Text: "second generation"}, nil
}
func (f *alreadyStartedExec) RunChannel(_ context.Context, _ ChannelTurn, delta func(string) error) (Result, error) {
	if f.emit && delta != nil {
		_ = delta("first generation")
	}
	err := error(&Failure{Code: "chat_tools_unsupported", Msg: "undeclared tool after inference"})
	if f.preflight {
		err = toolsRefused("channel unavailable", nil)
	}
	return Result{Usage: f.usage}, err
}

func TestPlainChatNeverFallsBackAfterModelWork(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name            string
			usage           Usage
			emit, preflight bool
		}{
			{name: "post-inference rejection"},
			{name: "known usage", usage: Usage{PromptTokens: 100, CompletionTokens: 3}, preflight: true},
			{name: "known premium charge", usage: Usage{PremiumRequests: 1}, preflight: true},
			{name: "known credit charge", usage: Usage{NanoAIU: 100}, preflight: true},
			{name: "emitted output", emit: true, preflight: true},
		} {
			if tc.emit && !stream {
				continue
			}
			t.Run(tc.name+map[bool]string{false: "/json", true: "/sse"}[stream], func(t *testing.T) {
				f := &alreadyStartedExec{usage: tc.usage, emit: tc.emit, preflight: tc.preflight}
				s := &Server{Runner: f, Token: "t", Models: []Model{{ID: "auto"}}}
				suffix := "false"
				if stream {
					suffix = "true"
				}
				rec := postChat(s, `{"model":"auto","stream":`+suffix+`,"messages":[{"role":"user","content":"hello"}]}`)
				if f.plain != 0 || strings.Contains(rec.Body.String(), "second generation") {
					t.Fatalf("performed another generation: plain=%d status=%d", f.plain, rec.Code)
				}
				if !tc.emit && rec.Code != http.StatusBadRequest {
					t.Fatalf("status=%d", rec.Code)
				}
			})
		}
	}
}

func TestWireUsagePreservesNativeCacheWrites(t *testing.T) {
	// CLI 1.0.105's live Hermes-shaped probe: three cold tokens and 7,405
	// cache-write tokens, with no cache read. The ledger must retain that split.
	u := openAIUsage(Usage{PromptTokens: 7408, CompletionTokens: 15, CachedWrite: 7405, ReasoningTokens: 8})
	d := u["prompt_tokens_details"].(map[string]any)
	if d["cache_write_tokens"] != 7405 {
		t.Fatalf("native cache writes lost on wire: %v", u)
	}
	if u["prompt_tokens"] != 7408 {
		t.Fatalf("inclusive input changed: %v", u)
	}
}

// CLI 1.0.115 and newer report tokens once per model call and keep only premium
// requests and AI credits in the checkpoint (shapes measured 2026-12-09).
const (
	evCallUsage = `{"type":"assistant.usage","data":{"model":"claude-haiku-5.5","provider":{"id":"copilot","kind":"copilot","label":"GitHub Copilot"},` +
		`"inputTokens":87,"outputTokens":9,"cacheReadTokens":50,"cacheWriteTokens":30,"reasoningTokens":5,"cost":1.0,"initiator":"user",` +
		`"copilotUsage":{"tokenDetails":[{"batchSize":1000000,"costPerBatch":100}]}}}`
	evSlimUsage = `{"type":"session.usage_checkpoint","data":{"totalNanoAiu":770000,"totalPremiumRequests":1,"modelCacheState":[],"promptCacheBreakState":[]}}`
)

func TestNewerCLIsReportTokensPerModelCall(t *testing.T) {
	second := `{"type":"assistant.usage","data":{"model":"claude-haiku-5.5","inputTokens":100,"outputTokens":4,"cacheReadTokens":80,"cacheWriteTokens":0,"initiator":"agent"}}`
	answer := `{"type":"assistant.message","data":{"content":"pong","model":"claude-haiku-5.5"}}`
	f := &fakeCLI{events: []string{evCallUsage, second, answer, evSlimUsage, evIdle}}
	res, err := f.drive(t, ChannelTurn{Model: "claude-haiku-5.5", Prompt: "User: ping"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := Usage{PromptTokens: 187, CompletionTokens: 13, CachedRead: 130, CachedWrite: 30, ReasoningTokens: 5, PremiumRequests: 1, NanoAIU: 770000, Model: "claude-haiku-5.5"}
	if res.Usage != want {
		t.Fatalf("usage = %+v, want %+v", res.Usage, want)
	}
}

// CLI 1.0.114 sends both: its checkpoint already holds the turn's tokens.
func TestACheckpointWithTokensWinsOverPerCallCounts(t *testing.T) {
	f := &fakeCLI{events: []string{evCallUsage, `{"type":"assistant.message","data":{"content":"ok"}}`, evUsage, evIdle}}
	res, err := f.drive(t, ChannelTurn{Model: "gpt-6-luna", Prompt: "User: hi"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Usage.PromptTokens != 100 || res.Usage.CompletionTokens != 5 || res.Usage.CachedWrite != 90 || res.Usage.ReasoningTokens != 0 {
		t.Fatalf("usage counted twice or from the wrong event: %+v", res.Usage)
	}
}

// A tool batch stops the turn: the call's tokens arrive before the batch (or,
// at worst, while the bridge drains), the checkpoint after the stop.
func TestAToolBatchKeepsItsCallTokens(t *testing.T) {
	for _, tc := range []struct {
		name            string
		events, aborted []string
	}{
		{"usage before the batch", []string{evCallUsage, evBatch}, []string{evSlimUsage, evIdle}},
		{"usage while draining", []string{evBatch}, []string{evCallUsage, evSlimUsage, evIdle}},
	} {
		f := &fakeCLI{events: tc.events, aborted: tc.aborted}
		res, err := f.drive(t, channelTurn(), nil)
		if err != nil || len(res.ToolCalls) != 2 {
			t.Fatalf("%s: res = %+v, err = %v", tc.name, res, err)
		}
		if res.Usage.PromptTokens != 87 || res.Usage.CompletionTokens != 9 || res.Usage.PremiumRequests != 1 || res.Usage.NanoAIU != 770000 {
			t.Fatalf("%s: usage = %+v", tc.name, res.Usage)
		}
	}
}
