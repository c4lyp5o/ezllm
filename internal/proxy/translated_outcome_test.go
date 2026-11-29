package proxy

import (
	"io"
	"strings"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/provider"
	"github.com/c4lyp5o/ezllm/internal/translate"
)

// A translated source that stops without its terminal event is a cut answer:
// hop health counts it as truncated, on every cell. A real error frame from
// the upstream stays failed — they are different facts.
func TestTranslatedCutStreamIsTruncated(t *testing.T) {
	messagesStart := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"half an ans\"}}\n\n"
	responsesStart := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"created_at\":1,\"status\":\"in_progress\",\"output\":[]}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"half an ans\"}\n\n"
	strict := translate.CodecOptions{MessagesUsage: translate.UsageExclusive}
	cases := []struct {
		name           string
		in             string
		source, target provider.Surface
		opts           translate.CodecOptions
		want           string
	}{
		{"strict messages source cut", messagesStart, provider.SurfaceAnthropic, provider.SurfaceChat, strict, StreamOutcomeTruncated},
		{"legacy responses source cut", responsesStart, provider.SurfaceResponses, provider.SurfaceAnthropic, translate.CodecOptions{Legacy: true}, StreamOutcomeTruncated},
		{"strict error frame", messagesStart + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n", provider.SurfaceAnthropic, provider.SurfaceChat, strict, StreamOutcomeFailed},
		{"strict complete", messagesStart + "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", provider.SurfaceAnthropic, provider.SurfaceChat, strict, StreamOutcomeCompleted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sr := translate.NewStreamReader(strings.NewReader(tc.in), tc.source, tc.target, "m", tc.opts)
			out, err := io.ReadAll(sr)
			if err != nil {
				t.Fatal(err)
			}
			if got := streamOutcomeFrom(sr); got != tc.want {
				t.Fatalf("outcome %q, want %q; client saw:\n%s", got, tc.want, out)
			}
		})
	}
}
