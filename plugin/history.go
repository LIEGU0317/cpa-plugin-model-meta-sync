package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	changelogPath         = "/changelog"
	changelogScriptPath   = "/changelog.js"
	changelogResourceBase = "/v0/resource/plugins/" + pluginName
	historySuffix         = ".model-meta-sync-history.json"
	historyLimit          = 50
)

//go:embed web/changelog.html
var changelogPage []byte

//go:embed web/changelog.js
var changelogScript []byte

// A reload can replace pluginState while a request on the old state is active.
var historyMu sync.Mutex

type historyRun struct {
	WrittenAt     time.Time         `json:"written_at"`
	ChangedFields int               `json:"changed_fields"`
	Providers     []historyProvider `json:"providers"`
}

type historyProvider struct {
	Name    string        `json:"name"`
	Changes []ModelChange `json:"changes"`
}

func recordHistory(report *RunReport) error {
	historyMu.Lock()
	defer historyMu.Unlock()

	run := historyRun{WrittenAt: time.Now().UTC(), ChangedFields: report.ChangedFields}
	for _, provider := range report.Providers {
		if len(provider.Changes) > 0 {
			run.Providers = append(run.Providers, historyProvider{Name: provider.Name, Changes: provider.Changes})
		}
	}
	entry, err := json.Marshal(run)
	if err != nil {
		return err
	}
	path := report.ConfigPath + historySuffix
	runs, err := readHistory(path)
	if err != nil {
		return err
	}
	if len(runs) >= historyLimit {
		runs = runs[:historyLimit-1]
	}
	runs = append([]json.RawMessage{entry}, runs...)

	staged, err := os.CreateTemp(filepath.Dir(path), ".model-meta-sync-history-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(staged.Name())
	writeErr := json.NewEncoder(staged).Encode(runs)
	if writeErr == nil {
		writeErr = staged.Sync()
	}
	if err := errors.Join(writeErr, staged.Close()); err != nil {
		return err
	}
	return os.Rename(staged.Name(), path)
}

// RawMessage preserves the original numeric values across reads and writes.
func readHistory(path string) ([]json.RawMessage, error) {
	var runs = []json.RawMessage{}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return runs, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &runs); err != nil {
		return nil, err
	}
	return runs, nil
}

func (p *pluginState) historyResponse() (pluginapi.ManagementResponse, error) {
	path, err := resolveConfigPath(p.cfg.ConfigPath)
	var runs []json.RawMessage
	if err == nil {
		historyMu.Lock()
		runs, err = readHistory(path + historySuffix)
		historyMu.Unlock()
	}
	status := http.StatusOK
	var payload any = map[string]any{"ok": true, "runs": runs}
	if err != nil {
		status = http.StatusInternalServerError
		payload = map[string]any{"ok": false, "error": "could not read model metadata change history"}
	}
	response, responseErr := jsonResponse(status, payload)
	response.Headers["Cache-Control"] = []string{"no-store"}
	return response, responseErr
}

func changelogResource(contentType string, body []byte) pluginapi.ManagementResponse {
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers: map[string][]string{
			"Content-Type":            {contentType},
			"Cache-Control":           {"no-cache"},
			"X-Content-Type-Options":  {"nosniff"},
			"Content-Security-Policy": {"default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'"},
		},
		Body: body,
	}
}
