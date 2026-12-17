package proxy

import (
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Bounds for the ledger's request-id columns: the values come from a provider,
// so their length is not ours to trust.
const (
	maxRequestID        = 128
	maxFailedRequestIDs = 1024
)

// upstreamRequestID is the id the provider gave this response, the one its
// support can look up. request-id is Anthropic's, x-request-id is OpenAI's and
// most others'. cf-ray is only Cloudflare's trace of the edge hop, so it is the
// last resort and says what it is.
func upstreamRequestID(h http.Header) string {
	for _, name := range [...]string{"Request-Id", "X-Request-Id"} {
		if v := h.Get(name); v != "" {
			return clipRequestID(v, maxRequestID)
		}
	}
	if v := h.Get("Cf-Ray"); v != "" {
		return clipRequestID("cf-ray:"+v, maxRequestID)
	}
	return ""
}

func clipRequestID(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// attemptRef is one upstream response that carried a request id.
type attemptRef struct {
	namespace, model, id string
	status               int
}

// failedRequestIDs lists the ids of every response except the one the client
// got (served): same-hop retries and failed-over hops alike.
func failedRequestIDs(refs []attemptRef, served string) string {
	var b strings.Builder
	for _, r := range refs {
		if r.id == served {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(r.namespace + "/" + r.model + " " + strconv.Itoa(r.status) + " " + r.id)
	}
	return clipRequestID(b.String(), maxFailedRequestIDs)
}
