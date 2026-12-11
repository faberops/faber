package notify

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/connector/slack"
)

func TestChatApprovalContent(t *testing.T) {
	for _, base := range []string{"", "https://faber.example.com/", "https://faber.ops.example"} {
		msg := Notification{
			Event: EventWaitingApproval, RunID: "run-1", Namespace: "ops", RunName: "run-name",
			RunURL: BuildRunURL(base, "run-1"), Summary: "Approval requested",
			Details: map[string]any{"expiresAt": "tomorrow", "diffSummary": "2 files, +10/-3 lines", "costUsd": 2.5},
		}
		for name, format := range map[string]func(Notification) string{
			"slack": formatSlackMarkdown, "discord": formatDiscordMarkdown, "apprise": formatAppriseMarkdown,
			"matrix plain": formatMatrixPlain, "matrix html": formatMatrixHTML,
		} {
			t.Run(name+"/"+base, func(t *testing.T) {
				text := format(msg)
				for _, expected := range []string{"Expires at", "Cost (USD)", "2 files, +10/-3 lines", "faberctl runs approve run-1", "faberctl runs reject run-1"} {
					if !strings.Contains(text, expected) {
						t.Errorf("missing %q in %s", expected, text)
					}
				}
				if strings.Contains(text, "expiresAt") || strings.Contains(text, "faber.example.com") ||
					strings.Contains(text, "https://faber.ops.example/#/runs?run=run-1") != (base == "https://faber.ops.example") {
					t.Errorf("unexpected approval content: %s", text)
				}
			})
		}
	}
}

func TestChatSinkSlackApprovalButtons(t *testing.T) {
	for _, event := range []string{EventWaitingApproval, EventPROpened, EventFailed, EventCircuitOpen} {
		t.Run(event, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					Text   string `json:"text"`
					Blocks []struct {
						Type     string `json:"type"`
						Elements []struct {
							ActionID string `json:"action_id"`
							Value    string `json:"value"`
						} `json:"elements"`
					} `json:"blocks"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode Slack payload: %v", err)
					return
				}
				if event != EventWaitingApproval {
					if len(payload.Blocks) != 0 {
						t.Error("non-approval event has interactive blocks")
					}
					return
				}
				if payload.Text == "" || len(payload.Blocks) != 2 || payload.Blocks[0].Type != "section" || payload.Blocks[1].Type != "actions" || len(payload.Blocks[1].Elements) != 2 {
					t.Errorf("incomplete approval payload: %+v", payload)
					return
				}
				for i, want := range []string{slack.ActionIDApprove, slack.ActionIDReject} {
					button := payload.Blocks[1].Elements[i]
					var val slack.ActionValue
					if err := json.Unmarshal([]byte(button.Value), &val); err != nil || button.ActionID != want ||
						val != (slack.ActionValue{Namespace: "ops", RunID: "run-1", RunName: "run-name"}) {
						t.Errorf("unexpected Slack action: %+v, %+v, %v", button, val, err)
					}
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			sink, err := NewChatSink(ChatConfig{Type: SinkTypeSlack, URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			if err := sink.Send(t.Context(), Notification{Event: event, RunID: "run-1", Namespace: "ops", RunName: "run-name"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
