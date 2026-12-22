package proxy

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/c4lyp5o/ezllm/internal/jsonbody"
)

// mediaPartTokens is what one inline picture, sound or file counts as in the
// context estimate. A picture reads as roughly 1,600 tokens at most; what
// matters is that its base64 is not counted as text.
const mediaPartTokens = 1600

// RequestTooLong reports that every candidate hop has a context window smaller
// than the request. It is about the REQUEST: the server answers 400, the
// status on which clients compact their history and try again.
type RequestTooLong struct {
	Estimated int64 // tokens, estimated
	Max       int64 // the largest window among the hops
}

func (e *RequestTooLong) Error() string {
	return fmt.Sprintf("prompt is too long: about %d tokens > %d maximum, the largest context window of this model's providers (max_context_tokens)", e.Estimated, e.Max)
}

// estimateTokens sizes a request for the context filter: 4 bytes per token,
// with inline media counted as mediaPartTokens each. The body is only walked
// when its plain size is over limit, so an ordinary request costs a division.
func estimateTokens(body []byte, doc *jsonbody.BodyDoc, limit int64) int64 {
	n := int64(len(body)) / 4
	if n <= limit {
		return n
	}
	if isMultipartBody(body) {
		return 0 // an uploaded file, not a prompt
	}
	var m map[string]any
	if doc != nil {
		m = doc.Map()
	} else if json.Unmarshal(body, &m) != nil {
		return n
	}
	bytes, parts := inlineMedia("", m)
	return (int64(len(body))-bytes)/4 + parts*mediaPartTokens
}

// inlineMedia finds base64 media in a decoded body: data: URLs anywhere, and
// the fields that hold bare base64 (Anthropic source.data, input_audio.data,
// file_data). It returns their total length and how many there are.
func inlineMedia(key string, v any) (size, parts int64) {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			s, p := inlineMedia(k, x)
			size, parts = size+s, parts+p
		}
	case []any:
		for _, x := range v {
			s, p := inlineMedia("", x)
			size, parts = size+s, parts+p
		}
	case string:
		if isInlineMedia(key, v) {
			return int64(len(v)), 1
		}
	}
	return size, parts
}

func isInlineMedia(key, s string) bool {
	if strings.HasPrefix(s, "data:") {
		return strings.Contains(s[:min(len(s), 128)], ";base64,")
	}
	// Short values cannot matter, and prose in a field of the same name is
	// told apart by its spaces.
	return (key == "data" || key == "file_data") && len(s) > 1024 && !strings.ContainsAny(s[:1024], " \t{<")
}
