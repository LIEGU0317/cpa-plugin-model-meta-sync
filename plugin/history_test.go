package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestChangeHistoryRecordsOnlyWritesAndSurvivesReload(t *testing.T) {
	var upstreamStatus atomic.Int32
	upstreamStatus.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(upstreamStatus.Load()))
		_, _ = w.Write([]byte(testUpstreamBody))
	}))
	defer server.Close()

	p, path := newTestPlugin(t, "always", server.URL)
	fixture := strings.Replace(testConfigYAML("always"), "http://127.0.0.1:19001", server.URL, 1)
	if err := os.WriteFile(path, []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if report, err := p.runSync(ctx, syncOptions{DryRun: true}); err != nil || report.Written || report.ChangedFields == 0 {
		t.Fatalf("preview did not compute a patch: %+v, %v", report, err)
	}
	request := pluginapi.ManagementRequest{Method: "GET", Path: "/v0/management/model-meta-sync/changelog"}
	if response, err := p.HandleManagement(ctx, request); err != nil || string(response.Body) != `{"ok":true,"runs":[]}` {
		t.Fatalf("history after preview: %s, %v", response.Body, err)
	}
	if _, err := os.Stat(path + historySuffix); !os.IsNotExist(err) {
		t.Fatalf("preview or history read created a history file: %v", err)
	}
	if report, err := p.runSync(ctx, syncOptions{}); err != nil || !report.Written {
		t.Fatalf("sync did not write: %+v, %v", report, err)
	}
	if report, err := p.runSync(ctx, syncOptions{}); err != nil || report.Written {
		t.Fatalf("second sync was not a no-op: %+v, %v", report, err)
	}
	upstreamStatus.Store(http.StatusInternalServerError)
	if _, err := p.runSync(ctx, syncOptions{}); err == nil {
		t.Fatal("sync unexpectedly succeeded with a failing upstream")
	}

	reloaded, err := buildPlugin([]byte(fmt.Sprintf("config_path: %q\nsync_on_start: false\n", path)), "")
	if err != nil {
		t.Fatal(err)
	}
	response, err := reloaded.HandleManagement(ctx, request)
	if err != nil || response.StatusCode != 200 || response.Headers["Cache-Control"][0] != "no-store" {
		t.Fatalf("get persisted history: %+v, %v", response, err)
	}
	var result struct{ Runs []historyRun }
	if err := json.Unmarshal(response.Body, &result); err != nil || len(result.Runs) != 1 {
		t.Fatalf("want one write in history: %s, %v", response.Body, err)
	}
	providers := result.Runs[0].Providers
	if len(providers) != 1 || providers[0].Name != "Magpie" || len(providers[0].Changes) != 3 {
		t.Fatalf("unexpected provider changes: %+v", providers)
	}
	model := providers[0].Changes[1]
	if model.Name != "auto/model-b" || model.Alias != "model-b" || model.Fields[0] != (FieldChange{Field: "display-name", Before: "keep-me", After: "Model B"}) {
		t.Fatalf("unexpected field changes: %+v", model)
	}
	if strings.Contains(string(response.Body), path) || strings.Contains(string(response.Body), "sk-test") {
		t.Fatalf("history contains config details: %s", response.Body)
	}
	request.Method = "POST"
	if response, err := reloaded.HandleManagement(ctx, request); err != nil || response.StatusCode != 404 {
		t.Fatalf("history unexpectedly accepts writes: %+v, %v", response, err)
	}
}
