package commands

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/ziyan/mm/internal/printer"
)

func newTestEvent(eventType model.WebsocketEventType, data map[string]any) *model.WebSocketEvent {
	event := model.NewWebSocketEvent(eventType, "", "channel1", "", nil, "")
	for key, value := range data {
		event.Add(key, value)
	}
	return event
}

func TestIsPostMentioningUser(t *testing.T) {
	tests := []struct {
		name  string
		event *model.WebSocketEvent
		want  bool
	}{
		{"mentioned", newTestEvent(model.WebsocketEventPosted, map[string]any{"mentions": `["user1","user2"]`}), true},
		{"someone else", newTestEvent(model.WebsocketEventPosted, map[string]any{"mentions": `["user2"]`}), false},
		{"longer id", newTestEvent(model.WebsocketEventPosted, map[string]any{"mentions": `["user11"]`}), false},
		{"no mentions", newTestEvent(model.WebsocketEventPosted, nil), false},
		{"malformed", newTestEvent(model.WebsocketEventPosted, map[string]any{"mentions": "user1"}), false},
		{"edited post", newTestEvent(model.WebsocketEventPostEdited, map[string]any{"mentions": `["user1"]`}), false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isPostMentioningUser(test.event, "user1"); got != test.want {
				t.Errorf("isPostMentioningUser() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestPrintEventJson(t *testing.T) {
	var output bytes.Buffer
	originalStdout := printer.Stdout
	printer.Stdout = &output
	defer func() { printer.Stdout = originalStdout }()

	if err := printEventJson(newTestEvent(model.WebsocketEventPosted, map[string]any{"mentions": `["user1"]`})); err != nil {
		t.Fatalf("printEventJson() error = %v", err)
	}
	if lineCount := strings.Count(output.String(), "\n"); lineCount != 1 {
		t.Errorf("an event takes %d lines, want 1", lineCount)
	}
	var decoded struct {
		Event     string         `json:"event"`
		Data      map[string]any `json:"data"`
		Broadcast struct {
			ChannelID string `json:"channel_id"`
		} `json:"broadcast"`
	}
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, output.String())
	}
	if decoded.Event != "posted" || decoded.Data["mentions"] != `["user1"]` || decoded.Broadcast.ChannelID != "channel1" {
		t.Errorf("unexpected event: %s", output.String())
	}
}
