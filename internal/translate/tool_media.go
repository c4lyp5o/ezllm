package translate

import (
	"bytes"
	"encoding/json"
	"strings"
)

// toolResult splits an Anthropic tool_result's content into text and pictures.
// The chat and Responses tool messages carry text only, so the pictures (a
// screenshot Claude Code read, say) follow in a user message; dropped, the
// model saw an empty result and guessed.
func toolResult(content any) (text string, images []string) {
	blocks, ok := content.([]any)
	if !ok {
		return flattenText(content), nil
	}
	var texts []string
	for _, b := range blocks {
		block, ok := b.(map[string]any)
		if !ok {
			continue
		}
		switch block["type"] {
		case "text":
			texts = append(texts, blockString(block, "text"))
		case "image":
			if url := anthropicImageURL(block); url != "" {
				images = append(images, url)
			}
		case "document":
			texts = append(texts, documentText(block))
		}
	}
	text = strings.Join(texts, "\n")
	if text == "" && len(images) > 0 {
		text = "[image: see the next message]"
	}
	return text, images
}

// documentText is what a model that takes no documents gets in place of one:
// a plain-text document's own text, or a note that something is missing.
func documentText(block map[string]any) string {
	src, _ := block["source"].(map[string]any)
	if src["type"] == "text" {
		return blockString(src, "data")
	}
	name := blockString(block, "title")
	if name == "" {
		name = "a document"
	}
	return "[" + name + " was attached here, but this model's API cannot read it]"
}

// unmarshalExact is json.Unmarshal with numbers kept as written: read as
// floats, a 19-digit id in a tool call came back rounded.
func unmarshalExact(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(v)
}

// minResponsesOutput is the Responses API's floor for max_output_tokens. Claude
// Code checks a key with max_tokens: 1, which it refuses.
const minResponsesOutput = 16

func responsesOutputLimit(n int) int {
	if n > 0 && n < minResponsesOutput {
		return minResponsesOutput
	}
	return n
}
