package tui

import (
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// InputRefusedError is a host's refusal of a prompt before any of it ran. The
// composer takes the input back, so nothing typed is lost.
type InputRefusedError struct {
	Text   string
	Images []llm.ImageBlock
	Err    error
}

func (e *InputRefusedError) Error() string {
	return "not sent, and left in the prompt: " + e.Err.Error()
}

func (e *InputRefusedError) Unwrap() error { return e.Err }

// restoreInput puts a refused prompt back ahead of whatever was typed since.
func (v *AgentView) restoreInput(refused *InputRefusedError) {
	since := v.Prompt.RawValue()
	text := refused.Text
	if since != "" {
		text = strings.TrimPrefix(text+"\n"+since, "\n")
	}
	v.Prompt.SetCursor(0)
	v.Prompt.SetValue(text)
	for _, img := range refused.Images {
		if _, err := v.Prompt.InsertImage(ui.ImageAttachment{MediaType: img.MediaType, Data: img.Data}); err != nil {
			v.Apply(ui.Event{Kind: ui.KindError, Text: "an attached image could not be put back: " + err.Error()})
		}
	}
}
