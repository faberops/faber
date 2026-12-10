package forgetypes

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDoJSON_SuccessAndHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			w.WriteHeader(http.StatusCreated)
			if _, err := w.Write([]byte(`{"id":42}`)); err != nil {
				t.Errorf("write ok: %v", err)
			}
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
		if _, err := w.Write([]byte(`{"message":"Pull Request is not mergeable"}`)); err != nil {
			t.Errorf("write err: %v", err)
		}
	}))
	defer srv.Close()

	var out struct{ ID int }
	status, err := DoJSON(context.Background(), HTTPRequest{
		Client: srv.Client(), Method: http.MethodPost, URL: srv.URL + "/ok",
		Body: map[string]string{"a": "b"}, Provider: "github", Operation: "create item",
	}, &out)
	if err != nil || status != http.StatusCreated || out.ID != 42 {
		t.Fatalf("DoJSON ok failed: status=%d out=%+v err=%v", status, out, err)
	}

	_, err = DoJSON(context.Background(), HTTPRequest{
		Client: srv.Client(), Method: http.MethodPut, URL: srv.URL + "/fail",
		Provider: "github", Operation: "merge PR",
	}, nil)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected HTTPError 405, got %v", err)
	}
	if msg := ExtractAPIMessage(httpErr.Body); msg != "Pull Request is not mergeable" {
		t.Fatalf("unexpected message: %q", msg)
	}
}
