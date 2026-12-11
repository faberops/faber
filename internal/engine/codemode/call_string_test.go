package codemode_test

import (
	"context"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/engine/codemode"
)

func TestCallAcceptsStringToolName(t *testing.T) {
	k8sGet := makeJSONTool("k8s_get", "Get object.", `{"type":"object","properties":{"name":{"type":"string"}}}`, func(_ context.Context, args map[string]any) (any, error) {
		return map[string]any{"got": args["name"]}, nil
	})
	rt := codemode.NewRuntime(codemode.DefaultConfig(), []codemode.ToolBinding{k8sGet}, codemode.Hooks{})
	res, err := rt.Execute(context.Background(), `result(batch([call("k8s.get", name="a"), call("k8s_get", name="b")]))`)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !strings.Contains(string(res.ResultJSON), `"got":"a"`) || !strings.Contains(string(res.ResultJSON), `"got":"b"`) {
		t.Fatalf("unexpected result: %s", res.ResultJSON)
	}
}
