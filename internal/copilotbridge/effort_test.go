package copilotbridge

import "testing"

// reasoning_effort and parallel_tool_calls reach the session as the SDK's
// inference options (nested on protocol 4); an effort the CLI does not
// define is refused, not dropped.
func TestEffortAndParallelToolsReachTheSession(t *testing.T) {
	req, err := ParseRequest([]byte(`{"model":"gpt-6-luna","reasoning_effort":"High","parallel_tool_calls":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || req.Effort != "high" || req.ParallelTools == nil || *req.ParallelTools {
		t.Fatalf("effort=%q parallel=%v err=%v", req.Effort, req.ParallelTools, err)
	}
	if _, err := ParseRequest([]byte(`{"model":"m","reasoning_effort":"loud","messages":[{"role":"user","content":"hi"}]}`)); err == nil {
		t.Fatal("reasoning_effort loud was accepted")
	}
	turn := ChannelTurn{Model: req.Model, Effort: req.Effort, ParallelTools: req.ParallelTools}
	inf, _ := (&rpcConn{protocol: 4}).createParams(turn)["inference"].(map[string]any)
	if inf["reasoningEffort"] != "high" || inf["allowMultipleToolCalls"] != false {
		t.Fatalf("protocol 4 inference = %v", inf)
	}
	flat := (&rpcConn{protocol: 3}).createParams(turn)
	if flat["reasoningEffort"] != "high" || flat["allowMultipleToolCalls"] != false {
		t.Fatalf("protocol 3 params = %v", flat)
	}
	if _, set := sessionConfig(ChannelTurn{Model: "m"})["reasoningEffort"]; set {
		t.Fatal("no effort asked, yet the session got one")
	}
}

// Without reasoning_effort a Claude model runs at its API default, not the CLI's
// medium for everything; other models are left to the CLI.
func TestClaudeModelsGetTheirAPIDefaultEffort(t *testing.T) {
	for model, want := range map[string]string{"claude-sonnet-5.5": "high", "claude-haiku-5.5": "medium", "claude-opus-5.5": "medium", "gpt-6.2-sol": "", "auto": ""} {
		req, err := ParseRequest([]byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil || req.Effort != want {
			t.Errorf("%s: effort %q, want %q (%v)", model, req.Effort, want, err)
		}
	}
	req, err := ParseRequest([]byte(`{"model":"claude-sonnet-5.5","reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || req.Effort != "low" {
		t.Errorf("the client's effort must win: %q (%v)", req.Effort, err)
	}
}
