package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestReactionClientAddReaction(t *testing.T) {
	type recordedCall struct {
		Path      string
		Auth      string
		Channel   string
		Timestamp string
		Name      string
	}

	var (
		mu    sync.Mutex
		calls []recordedCall
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		calls = append(calls, recordedCall{
			Path:      r.URL.Path,
			Auth:      r.Header.Get("Authorization"),
			Channel:   body["channel"],
			Timestamp: body["timestamp"],
			Name:      body["name"],
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if body["name"] == ReactionThumbsUp {
			if _, writeErr := w.Write([]byte(`{"ok":false,"error":"already_reacted"}`)); writeErr != nil {
				t.Errorf("write response: %v", writeErr)
			}
			return
		}
		if _, writeErr := w.Write([]byte(`{"ok":true}`)); writeErr != nil {
			t.Errorf("write response: %v", writeErr)
		}
	}))
	defer srv.Close()

	client, err := NewReactionClient(srv.URL, "xoxb-test-secret-token", srv.Client())
	if err != nil {
		t.Fatalf("NewReactionClient: %v", err)
	}

	reactions := []string{ReactionEyes, ReactionRocket, ReactionThumbsUp, ReactionConfused}
	for _, rx := range reactions {
		if err := client.AddReaction(context.Background(), "C12345", "1700000000.000100", rx); err != nil {
			t.Fatalf("AddReaction(%q): %v", rx, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != len(reactions) {
		t.Fatalf("expected %d reactions.add calls, got %d", len(reactions), len(calls))
	}
	for i, want := range reactions {
		got := calls[i]
		if got.Path != "/reactions.add" {
			t.Errorf("call %d path = %q, want /reactions.add", i, got.Path)
		}
		if got.Auth != "Bearer xoxb-test-secret-token" {
			t.Errorf("call %d auth = %q", i, got.Auth)
		}
		if got.Channel != "C12345" || got.Timestamp != "1700000000.000100" || got.Name != want {
			t.Errorf("call %d = %+v, want channel=C12345 ts=1700000000.000100 name=%q", i, got, want)
		}
	}
}

func TestReactionClientErrorAndValidation(t *testing.T) {
	if _, err := NewReactionClient("", "", nil); err == nil {
		t.Fatal("expected error for empty bot token")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, writeErr := w.Write([]byte(`{"ok":false,"error":"channel_not_found"}`)); writeErr != nil {
			t.Errorf("write response: %v", writeErr)
		}
	}))
	defer srv.Close()

	client, err := NewReactionClient(srv.URL, "xoxb-secret-token", srv.Client())
	if err != nil {
		t.Fatalf("NewReactionClient: %v", err)
	}
	if err := client.AddReaction(context.Background(), "C999", "1700000000.000100", ReactionEyes); err == nil || !strings.Contains(err.Error(), "channel_not_found") {
		t.Fatalf("expected channel_not_found error, got %v", err)
	}
}
