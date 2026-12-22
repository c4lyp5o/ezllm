package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/c4lyp5o/ezllm/internal/claudeweb"
	"github.com/c4lyp5o/ezllm/internal/provider"
	"github.com/c4lyp5o/ezllm/internal/store"
)

// The claude-web bridge: loopback-internal OpenAI-wire routes the
// claude-web adapter rewrites hops to. Behind it, internal/claudeweb drives
// claude.ai with the Chrome TLS profile (mount: docs/design/claude-web-design.md).
//
// Mount: POST /internal/claudeweb/v1/chat/completions, GET /internal/claudeweb/v1/models.
// Auth: the stamped account header maps to an ENABLED claude-web account;
// the credential is the stamped key (or the account's stored key).
//
// Conversation scope: ONE upstream conversation per request. The prompt is
// the caller's whole flattened history, so chaining requests into a shared
// conversation adds nothing and leaks one caller's turns into another's
// context. The cached per-account client only saves org discovery.

const claudeWebBridgePrefix = "/internal/claudeweb/v1"

type claudeWebBridge struct {
	db *store.DB
	// newClient builds a session client (injected for tests: a plain-HTTP
	// fetcher against a mock).
	newClient func(ctx context.Context, acct *provider.Account, key string) (*claudeweb.Client, error)
	fetcher   claudeweb.Fetcher // nil = the production uTLS fetcher

	mu      sync.Mutex
	clients map[int64]cachedClaudeWebClient
	// genLocks serializes per-account use of a cached client. The client
	// carries mutable conversation state (convID/parentUUID/orgID) and is
	// explicitly not safe for concurrent use, so two chats on one web
	// account must not run at once.
	genLocks map[int64]*sync.Mutex
}

func newClaudeWebBridge(db *store.DB, fetcher claudeweb.Fetcher) *claudeWebBridge {
	b := &claudeWebBridge{db: db, fetcher: fetcher, clients: map[int64]cachedClaudeWebClient{}, genLocks: map[int64]*sync.Mutex{}}
	b.newClient = b.clientFor
	return b
}

// cachedClaudeWebClient is one account's session client and the cookie it
// was built from.
type cachedClaudeWebClient struct {
	client  *claudeweb.Client
	cookie  string
	fetcher claudeweb.Fetcher // closed when a new cookie replaces this client
}

// clientFor is the production client builder: normalizes the stamped
// sessionKey and caches one client per account (one conversation each). The
// cache is valid only for the cookie it was built from: a replaced or
// rotated key gets a fresh client instead of the old session.
func (b *claudeWebBridge) clientFor(_ context.Context, acct *provider.Account, key string) (*claudeweb.Client, error) {
	cookie, err := claudeweb.NormalizeSessionCookie(key)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if c, ok := b.clients[acct.ID]; ok {
		if c.cookie == cookie {
			return c.client, nil
		}
		// The replaced session's fetcher holds a live connection: drop it
		// now rather than at its idle timeout.
		if closer, ok := c.fetcher.(interface{ Close() }); ok && c.fetcher != b.fetcher {
			closer.Close()
		}
	}
	var f claudeweb.Fetcher = claudeweb.NewTLSFetcher()
	if b.fetcher != nil {
		f = b.fetcher
	}
	c := claudeweb.New(f, cookie, "")
	b.clients[acct.ID] = cachedClaudeWebClient{client: c, cookie: cookie, fetcher: f}
	return c, nil
}

func (b *claudeWebBridge) register(mux *http.ServeMux) {
	mux.HandleFunc("POST "+claudeWebBridgePrefix+"/chat/completions", b.handleChatCompletions)
	mux.HandleFunc("GET "+claudeWebBridgePrefix+"/models", b.handleModels)
}

// resolve maps the stamped headers to an enabled claude-web account + client.
// The account id is returned too: callers serialize per-account generation
// with lockFor.
func (b *claudeWebBridge) resolve(r *http.Request) (*claudeweb.Client, int64, error) {
	acct, err := bridgeAccount(r, b.db, provider.KindClaudeWeb, provider.ClaudeWebAccountHeader)
	if err != nil {
		return nil, 0, err
	}
	acctID := acct.ID
	key := r.Header.Get(provider.ClaudeWebKeyHeader)
	if key == "" {
		pick, err := b.db.PickKey(r.Context(), acctID)
		if err != nil {
			return nil, 0, fmt.Errorf("claude-web bridge: pick key: %w", err)
		}
		key = pick.Plaintext
	}
	c, err := b.newClient(r.Context(), acct, key)
	if err != nil {
		return nil, 0, err
	}
	return c, acctID, nil
}

// lockFor returns the per-account generation mutex, creating it on first use.
func (b *claudeWebBridge) lockFor(acctID int64) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, ok := b.genLocks[acctID]
	if !ok {
		l = &sync.Mutex{}
		b.genLocks[acctID] = l
	}
	return l
}

// handleModels is the auth oracle: org discovery first (zero quota), then
// the bootstrap catalog. Dead cookie -> 401.
func (b *claudeWebBridge) handleModels(w http.ResponseWriter, r *http.Request) {
	c, acctID, err := b.resolve(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "authentication_error", err.Error())
		return
	}
	lock := b.lockFor(acctID)
	lock.Lock()
	defer lock.Unlock()
	if _, err := c.OrganizationID(r.Context()); err != nil {
		writeErr(w, claudeWebStatus(err), "authentication_error", err.Error())
		return
	}
	type modelEntry struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	list := struct {
		Object string       `json:"object"`
		Data   []modelEntry `json:"data"`
	}{Object: "list"}
	for _, id := range provider.ClaudeWebDefaultModels {
		list.Data = append(list.Data, modelEntry{ID: id, Object: "model", Created: 0, OwnedBy: "anthropic"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(list)
}

// handleChatCompletions translates one OpenAI chat turn into a claude-web
// completion (SSE or JSON out).
func (b *claudeWebBridge) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	c, acctID, err := b.resolve(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "authentication_error", err.Error())
		return
	}
	body, ok := readWebBridgeBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
		Stream         bool `json:"stream"`
		Tools          any  `json:"tools"`
		ResponseFormat any  `json:"response_format"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body")
		return
	}
	if req.Model == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	// Typed refusal: the web protocol has no structured output (design scope
	// fences). Tools pass through to claude.ai, but a tool call in the answer
	// cannot be handed back: the turn then fails with chat_tools_unsupported
	// (400), so a combo moves on to a hop that serves tools.
	if webBridgeWantsFormat(req.ResponseFormat) {
		writeErr(w, http.StatusBadRequest, "unsupported_feature",
			"claude-web does not support structured output (response_format)")
		return
	}
	if webBridgeHasImage(req.Messages) {
		writeErr(w, http.StatusBadRequest, "unsupported_feature",
			"claude-web does not support image input")
		return
	}
	// Serialize generation per account: the cached client owns mutable
	// conversation state and is not safe for concurrent use.
	lock := b.lockFor(acctID)
	lock.Lock()
	defer lock.Unlock()
	// No model gate: the web protocol has no discovery and ids pass through
	// (design doc). The bootstrap catalog seeds ROUTING; what the account can
	// actually serve is revealed by the upstream answer.
	opts := claudeweb.GenerateOptions{Model: req.Model, Prompt: flattenWebBridgeMessages(req.Messages)}
	if tools, ok := req.Tools.([]any); ok {
		opts.Tools = tools
	}
	chatID := "chatcmpl-cw-" + claudeweb.NewUUID()[:13]
	c.NewConversation() // under the account lock: never chain another caller's thread

	if !req.Stream {
		res, err := c.Generate(r.Context(), opts, nil)
		if err != nil {
			writeErr(w, claudeWebStatus(err), "upstream_error", err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(webBridgeChatResponse(chatID, req.Model, res.Text))
		return
	}

	fl, _ := w.(http.Flusher)
	// Headers are delayed until the first emit: a Generate failure before
	// any delta (dead session, challenge) must keep its real HTTP status
	// so the router can fail over — a committed 200 cannot. Same rule as
	// bridgeutil.ChatChunks.Begin.
	started := false
	begin := func() {
		if started {
			return
		}
		started = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
	}
	// roleSent tracks the opening role chunk separately: headers commit on
	// the first delta, but the wire shape historically opens with
	// role:"assistant" before any content — keep that order, just later.
	roleSent := false
	emit := func(role, content, finish string) {
		begin()
		if !roleSent {
			roleSent = true
			roleChunk := map[string]any{
				"id": chatID, "object": "chat.completion.chunk",
				"created": time.Now().Unix(), "model": req.Model,
				"choices": []any{map[string]any{
					"index": 0, "delta": map[string]any{"role": "assistant", "content": ""},
					"finish_reason": "",
				}},
			}
			data, _ := json.Marshal(roleChunk)
			fmt.Fprintf(w, "data: %s\n\n", data)
			if fl != nil {
				fl.Flush()
			}
		}
		chunk := map[string]any{
			"id": chatID, "object": "chat.completion.chunk",
			"created": time.Now().Unix(), "model": req.Model,
			"choices": []any{map[string]any{
				"index": 0, "delta": map[string]any{"role": role, "content": content},
				"finish_reason": finish,
			}},
		}
		data, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", data)
		if fl != nil {
			fl.Flush()
		}
	}
	_, err = c.Generate(r.Context(), opts, func(d string) { emit("", d, "") })
	if err != nil {
		if !started {
			// Nothing reached the client: answer with the failure's own
			// status (401/403/429/502) so failover can act on it.
			writeErr(w, claudeWebStatus(err), "upstream_error", err.Error())
			return
		}
		data, _ := json.Marshal(map[string]any{"error": map[string]any{
			"message": err.Error(), "type": "upstream_error",
		}})
		fmt.Fprintf(w, "data: %s\n\n", data)
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
		return
	}
	emit("", "", "stop")
	fmt.Fprint(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

// claudeWebStatus maps the typed client failures to HTTP: expired 401
// (classifies bad_credentials), challenge 403 with its own type, rate 429,
// cut/unavailable 502.
func claudeWebStatus(err error) int {
	switch {
	case errors.Is(err, claudeweb.ErrSessionExpired):
		return http.StatusUnauthorized
	case errors.Is(err, claudeweb.ErrCloudflareChallenge), errors.Is(err, claudeweb.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, claudeweb.ErrRateLimited):
		return http.StatusTooManyRequests
	case errors.Is(err, claudeweb.ErrToolCall):
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}
