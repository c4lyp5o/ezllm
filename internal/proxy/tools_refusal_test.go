package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The Copilot CLI bridge runs its own agent loop and refuses client tool
// schemas with a 400 coded chat_tools_unsupported. That 400 describes the HOP,
// so a combo must fail over to a hop that takes tools instead of ending the
// client run (measured 2026-11-05: Copilot first in its combo,
// three working hops behind it). The refused hop is not parked: it still serves
// requests without tools.
func TestToolsRefusalFailsOverWithoutParking(t *testing.T) {
	refused := upstub(t, http.StatusBadRequest,
		`{"error":{"message":"copilot-bridge: this Copilot hop runs the CLI's own agent loop and cannot accept client tool schemas","type":"invalid_request_error","code":"chat_tools_unsupported"}}`)
	defer refused.Close()
	good := upstub(t, http.StatusOK, `{"ok":true,"model":"capable"}`)
	defer good.Close()

	d := newDispatcher()
	req, body := reqWithBody(`{"model":"day","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f"}}]}`)
	rec := httptest.NewRecorder()

	routes := []Route{textRoute(refused.URL, "day"), textRoute(good.URL, "capable")}
	_, res, err := d.ForwardCandidates(context.Background(), rec, req, routes, body)
	if err != nil {
		t.Fatalf("ForwardCandidates: %v", err)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "capable") {
		t.Fatalf("client saw %d %s, want hop 2's 200 — a tools refusal must fail over", rec.Code, rec.Body.String())
	}
	if len(res.Attempts) != 1 || !strings.Contains(res.Attempts[0].Note, "[chat_tools_unsupported]") {
		t.Errorf("attempt trail = %+v, want the refused hop carrying its own cause", res.Attempts)
	}
	if cos := d.Cooldowns(); len(cos) != 0 {
		t.Errorf("Cooldowns() = %+v, want none — the hop is healthy for tool-less requests", cos)
	}
}

func TestUnsupportedOutputLimitFailsOverWithoutParking(t *testing.T) {
	refused := upstub(t, http.StatusBadRequest, `{"error":{"code":"chat_parameter_unsupported","message":"output token limits unsupported"}}`)
	defer refused.Close()
	good := upstub(t, http.StatusOK, `{"ok":true,"model":"capable"}`)
	defer good.Close()
	d := newDispatcher()
	req, body := reqWithBody(`{"model":"day","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	_, _, err := d.ForwardCandidates(context.Background(), rec, req, []Route{textRoute(refused.URL, "day"), textRoute(good.URL, "capable")}, body)
	if err != nil || rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "capable") {
		t.Fatalf("result = %d %s, %v", rec.Code, rec.Body.String(), err)
	}
	if cos := d.Cooldowns(); len(cos) != 0 {
		t.Fatalf("unexpected cooldown: %+v", cos)
	}
}

// A text-only hop (Antigravity) refuses an image part with
// chat_content_unsupported: the combo must move to a hop that takes images.
func TestContentRefusalFailsOverWithoutParking(t *testing.T) {
	refused := upstub(t, http.StatusBadRequest, `{"error":{"code":"chat_content_unsupported","message":"agy-bridge: content part type \"image_url\" is not supported"}}`)
	defer refused.Close()
	good := upstub(t, http.StatusOK, `{"ok":true,"model":"capable"}`)
	defer good.Close()
	d := newDispatcher()
	req, body := reqWithBody(`{"model":"day","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`)
	rec := httptest.NewRecorder()
	_, _, err := d.ForwardCandidates(context.Background(), rec, req, []Route{textRoute(refused.URL, "day"), textRoute(good.URL, "capable")}, body)
	if err != nil || rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "capable") {
		t.Fatalf("result = %d %s, %v — a content refusal must fail over", rec.Code, rec.Body.String(), err)
	}
	if cos := d.Cooldowns(); len(cos) != 0 {
		t.Fatalf("unexpected cooldown: %+v", cos)
	}
}

// A model or picture support this hop lacks is a fact about the hop as well.
func TestMissingModelOrVisionFailsOver(t *testing.T) {
	for _, code := range []string{"unknown_model", "model_not_found", "vision_unsupported", "unsupported_feature"} {
		refused := upstub(t, http.StatusBadRequest, `{"error":{"message":"not on this login","type":"invalid_request_error","code":"`+code+`"}}`)
		defer refused.Close()
		good := upstub(t, http.StatusOK, `{"ok":true,"model":"capable"}`)
		defer good.Close()
		d := newDispatcher()
		req, body := reqWithBody(`{"model":"day","messages":[{"role":"user","content":"hi"}]}`)
		rec := httptest.NewRecorder()
		_, _, err := d.ForwardCandidates(context.Background(), rec, req, []Route{textRoute(refused.URL, "day"), textRoute(good.URL, "capable")}, body)
		if err != nil || rec.Code != http.StatusOK {
			t.Errorf("%s: client saw %d %s (%v), want hop 2's 200", code, rec.Code, rec.Body, err)
		}
		if cos := d.Cooldowns(); len(cos) != 0 {
			t.Errorf("%s: Cooldowns() = %+v, want none", code, cos)
		}
	}
}
