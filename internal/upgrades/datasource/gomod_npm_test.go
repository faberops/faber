package datasource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGoModClient_ListReleasesAndUppercaseEscape(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("v1.2.0\nv1.3.0-rc.1\nv1.3.0\n")); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer srv.Close()
	cli, err := NewGoModClient(srv.URL, HTTPConfig{AllowPrivateNetworksForTesting: true, UsePlainHTTPForTesting: true})
	if err != nil {
		t.Fatalf("NewGoModClient: %v", err)
	}
	rels, err := cli.ListReleases(context.Background(), PackageQuery{PackageName: "github.com/Azure/go-sdk"})
	if err != nil || gotPath != "/github.com/!azure/go-sdk/@v/list" || len(rels) != 3 {
		t.Fatalf("unexpected result: path=%q len=%d err=%v", gotPath, len(rels), err)
	}
}

func TestNPMClient_ListReleasesScopedPackage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/@vitejs/plugin-react" {
			t.Errorf("unexpected npm path: %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"versions":{"5.0.0":{},"5.1.0":{}},"time":{"5.0.0":"2026-11-01T00:00:00Z","5.1.0":"2026-12-01T00:00:00Z"}}`)); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer srv.Close()
	cli, err := NewNPMClient(srv.URL, HTTPConfig{AllowPrivateNetworksForTesting: true, UsePlainHTTPForTesting: true})
	if err != nil {
		t.Fatalf("NewNPMClient: %v", err)
	}
	rels, err := cli.ListReleases(context.Background(), PackageQuery{PackageName: "@vitejs/plugin-react"})
	if err != nil || len(rels) != 2 || rels[1].Version != "5.1.0" || rels[1].PublishedAt == nil {
		t.Fatalf("unexpected npm releases: %+v err=%v", rels, err)
	}
}
