package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	response, err := p.HandleManagement(ctx, request)
	var emptyResult struct {
		Runs       []historyRun
		Page       int
		PageSize   int `json:"page_size"`
		TotalRuns  int `json:"total_runs"`
		TotalPages int `json:"total_pages"`
	}
	if err != nil || response.StatusCode != http.StatusOK || json.Unmarshal(response.Body, &emptyResult) != nil ||
		len(emptyResult.Runs) != 0 || emptyResult.Page != 1 || emptyResult.PageSize != historyPageSize ||
		emptyResult.TotalRuns != 0 || emptyResult.TotalPages != 0 {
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
	response, err = reloaded.HandleManagement(ctx, request)
	if err != nil || response.StatusCode != 200 || response.Headers["Cache-Control"][0] != "no-store" {
		t.Fatalf("get persisted history: %+v, %v", response, err)
	}
	var result struct {
		Runs       []historyRun
		Page       int
		PageSize   int `json:"page_size"`
		TotalRuns  int `json:"total_runs"`
		TotalPages int `json:"total_pages"`
	}
	if err := json.Unmarshal(response.Body, &result); err != nil || len(result.Runs) != 1 {
		t.Fatalf("want one write in history: %s, %v", response.Body, err)
	}
	if result.Page != 1 || result.PageSize != historyPageSize || result.TotalRuns != 1 || result.TotalPages != 1 {
		t.Fatalf("unexpected history pagination: %+v", result)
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

func TestChangeHistoryPaginatesTenRuns(t *testing.T) {
	p, path := newTestPlugin(t, "always", "")
	runs := make([]historyRun, 23)
	for i := range runs {
		runs[i] = historyRun{
			WrittenAt:     time.Date(2026, time.December, 2, 0, 0, i, 0, time.UTC),
			ChangedFields: i + 1,
		}
	}
	raw, err := json.Marshal(runs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+historySuffix, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	getPage := func(query url.Values) (historyResponsePayload, pluginapi.ManagementResponse) {
		t.Helper()
		request := pluginapi.ManagementRequest{
			Method: "GET",
			Path:   "/v0/management/model-meta-sync/changelog",
			Query:  query,
		}
		response, err := p.HandleManagement(context.Background(), request)
		if err != nil {
			t.Fatalf("get history page: %v", err)
		}
		var page historyResponsePayload
		if err := json.Unmarshal(response.Body, &page); err != nil {
			t.Fatalf("decode history page: %s, %v", response.Body, err)
		}
		return page, response
	}

	first, response := getPage(url.Values{})
	if response.StatusCode != http.StatusOK || len(first.Runs) != historyPageSize ||
		first.Page != 1 || first.PageSize != historyPageSize || first.TotalRuns != 23 || first.TotalPages != 3 {
		t.Fatalf("unexpected first page: %+v, status=%d", first, response.StatusCode)
	}
	var newest historyRun
	if err := json.Unmarshal(first.Runs[0], &newest); err != nil || newest.ChangedFields != 1 {
		t.Fatalf("unexpected newest run: %+v, %v", newest, err)
	}

	last, _ := getPage(url.Values{"page": {"3"}})
	if len(last.Runs) != 3 || last.Page != 3 || last.TotalRuns != 23 || last.TotalPages != 3 {
		t.Fatalf("unexpected last page: %+v", last)
	}
	var oldest historyRun
	if err := json.Unmarshal(last.Runs[2], &oldest); err != nil || oldest.ChangedFields != 23 {
		t.Fatalf("unexpected oldest run: %+v, %v", oldest, err)
	}

	clamped, _ := getPage(url.Values{"page": {"99"}})
	if clamped.Page != 3 || len(clamped.Runs) != 3 {
		t.Fatalf("out-of-range page was not clamped: %+v", clamped)
	}
	for _, rawPage := range []string{"0", "-1", "not-a-number"} {
		page, response := getPage(url.Values{"page": {rawPage}})
		if response.StatusCode != http.StatusBadRequest || page.OK || page.Runs != nil {
			t.Fatalf("page %q should be rejected: %+v, status=%d", rawPage, page, response.StatusCode)
		}
	}
}
