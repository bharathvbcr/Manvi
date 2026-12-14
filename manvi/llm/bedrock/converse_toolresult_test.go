package bedrock

import (
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// A tool result can carry an image (a screenshot from a computer tool, say).
// Converse takes images inside toolResult content, so the image reaches the
// model with the text beside it instead of being dropped.
func TestConverseToolResultKeepsItsImages(t *testing.T) {
	req := llm.Request{Messages: []llm.Message{{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{llm.ToolResultBlock{
			ToolCallID: "call-1",
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "the screen"},
				llm.ImageBlock{MediaType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}},
			},
		}},
	}}}
	body, err := encodeConverseBody(req, 1024, "")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Messages []struct {
			Content []struct {
				ToolResult struct {
					Content []struct {
						Text  *string `json:"text"`
						Image *struct {
							Format string `json:"format"`
							Source struct {
								Bytes string `json:"bytes"`
							} `json:"source"`
						} `json:"image"`
					} `json:"content"`
				} `json:"toolResult"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	content := doc.Messages[0].Content[0].ToolResult.Content
	if len(content) != 2 || content[0].Text == nil || *content[0].Text != "the screen" {
		t.Fatalf("tool result content = %s, want the text then the image", body)
	}
	if img := content[1].Image; img == nil || img.Format != "png" || img.Source.Bytes != "iVBORw==" {
		t.Fatalf("tool result image = %+v, want a png with its bytes", content[1].Image)
	}
}
