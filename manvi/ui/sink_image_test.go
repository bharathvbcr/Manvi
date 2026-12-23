package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

func TestJSONSinkDescribesImagesWithoutTheirBytes(t *testing.T) {
	var buf bytes.Buffer
	scrubber := credentials.NewScrubber()
	t.Cleanup(scrubber.Close)
	event := Event{Kind: KindToolResult, Images: []ImageAttachment{
		{MediaType: "image/png", ByteSize: 4, Alt: "shot", Data: []byte("\x89PNG")},
	}}
	NewJSONSink(&buf, scrubber).Emit(event)
	line := buf.String()
	if !strings.Contains(line, `"media_type":"image/png"`) || strings.Contains(line, `"data"`) {
		t.Fatalf("sink line = %s", line)
	}
	if len(event.Images[0].Data) != 4 {
		t.Fatal("the sink emptied the caller's attachment")
	}
}
