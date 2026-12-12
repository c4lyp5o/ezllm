package translate

import "strings"

// chatContentFromBlocks renders a turn's blocks as a chat content value:
// a plain string when only text is present (preserves the legacy shape), or
// an array of parts when images are involved.
func chatContentFromBlocks(blocks []Block) any {
	// Parts render IN BLOCK ORDER: collecting text and images separately
	// (the old shape) moved every text run ahead of every image, changing
	// what a caption refers to. Consecutive text blocks coalesce into one
	// part joined with \n — the legacy all-text shape is one joined string.
	var parts []map[string]any
	var textRun []string
	flushText := func() {
		if len(textRun) > 0 {
			parts = append(parts, map[string]any{"type": "text", "text": strings.Join(textRun, "\n")})
			textRun = nil
		}
	}
	anyImage := false
	for _, b := range blocks {
		switch b.Kind {
		case BlockText:
			if b.Text != "" {
				textRun = append(textRun, b.Text)
			}
		case BlockImage:
			anyImage = true
			flushText()
			parts = append(parts, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": b.ImageURL},
			})
		}
	}
	flushText()
	if !anyImage {
		if len(parts) == 0 {
			return ""
		}
		return parts[0]["text"].(string)
	}
	return parts
}
