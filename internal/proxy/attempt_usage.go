package proxy

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/c4lyp5o/ezllm/internal/store"
)

// drainGrace bounds how long discardAttempt will wait for an abandoned
// response body to finish so its usage can be tapped. Without it, a
// retryable-status upstream that holds the body open stalls failover until
// the client cancels (the upstream client has no overall timeout by
// design). 5s is ample for a body that is actually finishing; past it the
// body is closed and whatever usage was already tapped is recorded. A var
// so tests can shorten it.
var drainGrace = 5 * time.Second

// discardAttempt records only observed usage on an abandoned response. It
// never invents charges for an error that has no usage, and never folds one
// account's spend into another account's delivered result. The drain runs
// under a short derived deadline (drainGrace, or the caller's ctx if it
// ends sooner) so a stalled body cannot hold the failover open.
func discardAttempt(ctx context.Context, resp *http.Response, rt Route, res Result, start time.Time, led *attemptLedger) {
	if resp == nil {
		return
	}
	defer resp.Body.Close()
	dctx, cancel := context.WithTimeout(ctx, drainGrace)
	defer cancel()
	// Closing the body on deadline is what unblocks a Read stuck in the
	// transport; WithTimeout alone cannot interrupt an in-flight Read.
	stop := context.AfterFunc(dctx, func() { _ = resp.Body.Close() })
	defer stop()

	var usage *store.Usage
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		tap := NewUsageTapperFor(rt.EffectiveWire(), rt.Account.UsageConvention)
		reader := &sourceUsageReader{ReadCloser: resp.Body, tap: tap}
		_, _ = io.Copy(io.Discard, io.LimitReader(reader, maxBodyBytes))
		usage = tap.Usage()
	} else {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
		if err == nil && len(raw) <= maxBodyBytes {
			usage = tapJSONUsage(raw, rt.EffectiveWire(), rt.Account.UsageConvention)
		}
	}
	if usage == nil || led == nil {
		return
	}
	led.spent = append(led.spent, store.Call{
		TS: start, AccountID: rt.Account.ID, Account: rt.Account.Namespace, KeyID: rt.KeyID, KeyHint: rt.KeyHint,
		Model: rt.Model, Alias: rt.Alias, Surface: usageSurface(rt.Surface), Status: res.Status, Stream: res.Stream,
		Totalms: msPtr(time.Since(start)), EndpointID: res.EndpointID, UpstreamModel: res.UpstreamModel,
		UpstreamRequestID: res.UpstreamRequestID,
		TokensIn:          usage.In, TokensOut: usage.Out, TokensCachedRead: usage.CachedRead, TokensCachedWrite: usage.CachedWrite, ReasoningTokens: usage.Reasoning, RawUsage: store.RawJSON(usage.Raw),
		Translated: rt.EffectiveWire() != rt.Surface, Err: "upstream attempt discarded before delivery",
	})
}
