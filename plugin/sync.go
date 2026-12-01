package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ---------------------------------------------------------------------------
// upstream model representation (Magpie /v1/models and compatible gateways)
// ---------------------------------------------------------------------------

type upstreamModel struct {
	ID            string
	OwnedBy       string
	DisplayName   string
	ContextLength int64
	Input         []string
	Output        []string
	Reasoning     bool
	Levels        []string
}

type upstreamList struct {
	Data    []json.RawMessage `json:"data"`
	HasMore bool              `json:"has_more"`
	LastID  string            `json:"last_id"`
}

func (u upstreamModel) valueFor(field string) any {
	switch field {
	case "display-name":
		if u.DisplayName == "" {
			return nil
		}
		return u.DisplayName
	case "max-context-length":
		if u.ContextLength <= 0 {
			return nil
		}
		return u.ContextLength
	case "input-modalities":
		if len(u.Input) == 0 {
			return nil
		}
		return append([]string(nil), u.Input...)
	case "output-modalities":
		if len(u.Output) == 0 {
			return nil
		}
		return append([]string(nil), u.Output...)
	case "thinking":
		if !u.Reasoning || len(u.Levels) == 0 {
			return nil
		}
		return append([]string(nil), u.Levels...)
	}
	return nil
}

func parseUpstreamModel(raw json.RawMessage) upstreamModel {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return upstreamModel{}
	}
	m := upstreamModel{}
	m.ID = jsonString(obj["id"])
	m.OwnedBy = jsonString(obj["owned_by"])
	m.DisplayName = jsonString(obj["display_name"])
	if v := jsonString(obj["display-name"]); v != "" && m.DisplayName == "" {
		m.DisplayName = v
	}
	// Some gateways (workbuddy2api and other OpenAI-compatible relays) publish
	// the human label as "name" and the id as "id". Only take it when it is a
	// real label, never when it merely repeats the id.
	if m.DisplayName == "" {
		if v := jsonString(obj["name"]); v != "" && v != m.ID {
			m.DisplayName = v
		}
	}
	m.ContextLength = jsonInt(obj["context_length"])
	if m.ContextLength <= 0 {
		m.ContextLength = jsonInt(obj["context_window"])
	}
	if m.ContextLength <= 0 {
		m.ContextLength = jsonInt(obj["max_input_tokens"])
	}
	if mods, ok := obj["modalities"]; ok {
		var shape struct {
			Input  []string `json:"input"`
			Output []string `json:"output"`
		}
		if json.Unmarshal(mods, &shape) == nil {
			m.Input = cleanStrings(shape.Input)
			m.Output = cleanStrings(shape.Output)
		}
	}
	// StepFun catalogs can report vision separately from modalities.
	if len(m.Input) == 0 && jsonBool(obj["enable_vision_input"]) {
		m.Input = []string{"text", "image"}
	}
	m.Reasoning = upstreamReasoning(obj)
	m.Levels = upstreamLevels(obj)
	return m
}

// Keep the existing flags' OR semantics. StepFun is a fallback only when
// none declares a boolean; an explicit false is not a missing field.
func upstreamReasoning(obj map[string]json.RawMessage) bool {
	declared := false
	for _, key := range []string{"reasoning", "supports_reasoning", "only_reasoning"} {
		var flag *bool
		if json.Unmarshal(obj[key], &flag) == nil && flag != nil {
			if *flag {
				return true
			}
			declared = true
		}
	}
	return !declared && jsonBool(obj["enable_reason"])
}

// cpaThinkingLevels are the level names CPA understands. Anything else an
// upstream advertises is dropped instead of being written into config.yaml:
// the config has to stay within CPA's schema, not mirror the upstream dialect.
var cpaThinkingLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// upstreamLevels prefers existing ladder formats and the reasoning-only
// single effort before falling back to StepFun's reasoning_effort_support_list.
// Unknown level names are filtered out.
func upstreamLevels(obj map[string]json.RawMessage) []string {
	var levels []string
	levels = append(levels, jsonStrings(obj["reasoning_levels"])...)
	if len(levels) == 0 {
		var entries []struct {
			Effort string `json:"effort"`
		}
		if rawLevels, ok := obj["supported_reasoning_levels"]; ok {
			if json.Unmarshal(rawLevels, &entries) == nil {
				for _, entry := range entries {
					levels = append(levels, entry.Effort)
				}
			}
		}
	}
	if len(levels) == 0 {
		levels = append(levels, jsonStrings(obj["reasoning_supported_efforts"])...)
	}
	levels = filterThinkingLevels(levels)
	if len(levels) == 0 && jsonBool(obj["only_reasoning"]) {
		levels = filterThinkingLevels([]string{jsonString(obj["reasoning_effort"])})
	}
	if len(levels) == 0 {
		levels = filterThinkingLevels(jsonStrings(obj["reasoning_effort_support_list"]))
	}
	return levels
}

func filterThinkingLevels(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, item := range cleanStrings(in) {
		// Normalise case: CPA compares level names lower-case.
		level := strings.ToLower(item)
		if !isCPAThinkingLevel(level) || seen[level] {
			continue
		}
		seen[level] = true
		out = append(out, level)
	}
	return out
}

func isCPAThinkingLevel(level string) bool {
	for _, allowed := range cpaThinkingLevels {
		if level == allowed {
			return true
		}
	}
	return false
}

func jsonBool(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var flag bool
	if json.Unmarshal(raw, &flag) == nil {
		return flag
	}
	return false
}

func jsonString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func jsonInt(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return int64(f)
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		if v, err := n.Int64(); err == nil {
			return v
		}
	}
	return 0
}

func jsonStrings(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if json.Unmarshal(raw, &out) == nil {
		return out
	}
	return nil
}

func cleanStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, item := range in {
		v := strings.TrimSpace(item)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// ---------------------------------------------------------------------------
// upstream fetch
// ---------------------------------------------------------------------------

func modelsURL(baseURL, modelsPath string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("provider base-url is empty")
	}
	if _, err := url.Parse(base); err != nil {
		return "", fmt.Errorf("invalid provider base-url: %w", err)
	}
	path := modelsPath
	if strings.HasSuffix(base, "/v1") && strings.HasPrefix(path, "/v1/") {
		path = strings.TrimPrefix(path, "/v1")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return base + path, nil
}

// upstreamStatusError keeps the HTTP status so the caller can fall back to the
// next discovery path only when the path itself is wrong (404/405).
type upstreamStatusError struct {
	Code int
	Err  error
}

func (e *upstreamStatusError) Error() string { return e.Err.Error() }
func (e *upstreamStatusError) Unwrap() error { return e.Err }

func fetchUpstream(ctx context.Context, cfg Config, baseURL string, apiKeys []string, headers map[string]string, proxyURL, modelsPath string) ([]upstreamModel, error) {
	target, err := modelsURL(baseURL, modelsPath)
	if err != nil {
		return nil, err
	}
	client, errClient := httpClient(cfg, proxyURL)
	if errClient != nil {
		return nil, errClient
	}
	if len(apiKeys) == 0 {
		apiKeys = []string{""}
	}
	var lastErr error
	for _, apiKey := range apiKeys {
		models, errFetch := fetchUpstreamPages(ctx, client, target, apiKey, headers)
		if errFetch == nil {
			return models, nil
		}
		lastErr = errFetch
		var statusErr *upstreamStatusError
		// A missing endpoint is a property of the URL, not of the key, so the
		// caller can try its fallback path. Auth failures belong to the key.
		if errors.As(errFetch, &statusErr) && (statusErr.Code == http.StatusNotFound || statusErr.Code == http.StatusMethodNotAllowed) {
			return nil, errFetch
		}
	}
	return nil, lastErr
}

func httpClient(cfg Config, proxyURL string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// CPA gives `proxy-url` on a provider or credential three meanings: a real
	// proxy URL, the literal "direct"/"none" (bypass both the global proxy and
	// the environment proxies), and empty (inherit the parent setting). Parsing
	// "direct" as a URL yields a proxy with no host, which fails at dial time
	// with `dial tcp :0: connect: connection refused` - the provider then looks
	// unreachable even though its catalog is one hop away.
	switch strings.ToLower(strings.TrimSpace(proxyURL)) {
	case "direct", "none":
		transport.Proxy = nil
	case "":
		// Keep DefaultTransport's environment-proxy behaviour.
	default:
		parsed, err := url.Parse(proxyURL)
		if err != nil {
			return nil, fmt.Errorf("proxy-url: %w", err)
		}
		if parsed.Host == "" {
			return nil, fmt.Errorf("proxy-url %q: no host:port", proxyURL)
		}
		transport.Proxy = http.ProxyURL(parsed)
	}
	return &http.Client{Timeout: cfg.timeout(), Transport: transport}, nil
}

func fetchUpstreamPages(ctx context.Context, client *http.Client, target, apiKey string, headers map[string]string) ([]upstreamModel, error) {
	out := make([]upstreamModel, 0, 64)
	seen := map[string]bool{}
	next := target
	for page := 0; page < 20; page++ {
		req, errNew := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		if errNew != nil {
			return nil, errNew
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "cpa-model-meta-sync/"+pluginVersion)
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		if apiKey != "" && req.Header.Get("Authorization") == "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, errDo := client.Do(req)
		if errDo != nil {
			return nil, fmt.Errorf("GET %s: %w", redactURL(next), errDo)
		}
		body, errRead := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if errRead != nil {
			return nil, fmt.Errorf("read %s: %w", redactURL(next), errRead)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &upstreamStatusError{
				Code: resp.StatusCode,
				Err:  fmt.Errorf("GET %s: HTTP %d: %s", redactURL(next), resp.StatusCode, redactSnippet(body, apiKey)),
			}
		}
		var list upstreamList
		if errUnmarshal := json.Unmarshal(body, &list); errUnmarshal != nil {
			return nil, fmt.Errorf("decode %s: %w", redactURL(next), errUnmarshal)
		}
		for _, raw := range list.Data {
			model := parseUpstreamModel(raw)
			if model.ID == "" || seen[model.ID] {
				continue
			}
			seen[model.ID] = true
			out = append(out, model)
		}
		if !list.HasMore || strings.TrimSpace(list.LastID) == "" {
			break
		}
		parsed, errParse := url.Parse(target)
		if errParse != nil {
			break
		}
		query := parsed.Query()
		query.Set("after", list.LastID)
		parsed.RawQuery = query.Encode()
		next = parsed.String()
	}
	return out, nil
}

// redactURL masks the address of an upstream request. Reports and logs name
// providers, never their hosts: the plugin matches by name and has no reason to
// echo addresses (IPs, ports) anywhere.
func redactURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "***"
	}
	parsed.User = nil
	parsed.Host = "***"
	return parsed.String()
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// redactSnippet shortens an upstream error body and removes credentials from
// it. Error text reaches the journal and /status, and gateways echo the key
// they rejected.
func redactSnippet(b []byte, secrets ...string) string {
	s := snippet(b)
	for _, secret := range secrets {
		if len(secret) < 8 {
			continue
		}
		s = strings.ReplaceAll(s, secret, "***")
	}
	// Long tokens that are not the key we sent: hex strings and sk- style keys.
	s = tokenPattern.ReplaceAllString(s, "***")
	return s
}

var tokenPattern = regexp.MustCompile(`\b(?:sk-|rk-|key-|Bearer )?[A-Za-z0-9_\-]{24,}\b`)

// ---------------------------------------------------------------------------
// yaml helpers
// ---------------------------------------------------------------------------

func documentRoot(doc *yaml.Node) *yaml.Node {
	if doc == nil {
		return nil
	}
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		return doc.Content[0]
	}
	return doc
}

func mapLookup(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalarValue(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

func scalarSeq(n *yaml.Node) []string {
	if n == nil || n.Kind != yaml.SequenceNode {
		return nil
	}
	out := make([]string, 0, len(n.Content))
	for _, item := range n.Content {
		if item.Kind == yaml.ScalarNode {
			out = append(out, item.Value)
		}
	}
	return out
}

func newScalar(value, tag string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value}
}

func newStringSeq(values []string) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, value := range values {
		seq.Content = append(seq.Content, newScalar(value, "!!str"))
	}
	return seq
}

var modelKeyOrder = []string{
	"alias",
	"display-name",
	"force-mapping",
	"image",
	"input-modalities",
	"is-compat",
	"max-context-length",
	"name",
	"output-modalities",
	"thinking",
	"use-max-completion-tokens",
}

func keyRank(key string) int {
	for i, item := range modelKeyOrder {
		if item == key {
			return i
		}
	}
	return len(modelKeyOrder)
}

// setMapValue inserts or replaces key in a mapping node, keeping canonical order
// for newly inserted keys.
func setMapValue(m *yaml.Node, key string, value *yaml.Node) {
	if m == nil || m.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = value
			return
		}
	}
	insertAt := len(m.Content)
	for i := 0; i+1 < len(m.Content); i += 2 {
		if keyRank(m.Content[i].Value) > keyRank(key) {
			insertAt = i
			break
		}
	}
	next := make([]*yaml.Node, 0, len(m.Content)+2)
	next = append(next, m.Content[:insertAt]...)
	next = append(next, newScalar(key, "!!str"), value)
	next = append(next, m.Content[insertAt:]...)
	m.Content = next
}

// ---------------------------------------------------------------------------
// config document
// ---------------------------------------------------------------------------

type providerRef struct {
	index  int
	name   string
	node   *yaml.Node
	models *yaml.Node
}

type configDocument struct {
	path string
	raw  []byte
	mode os.FileMode
	doc  *yaml.Node
	hash string
	// indent is the file's own nesting step, so a rewrite does not reformat a
	// 2-space file into 4 spaces.
	indent int
}

func loadConfigDocument(path string) (*configDocument, error) {
	info, errStat := os.Stat(path)
	if errStat != nil {
		return nil, fmt.Errorf("stat config: %w", errStat)
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		return nil, fmt.Errorf("read config: %w", errRead)
	}
	doc, errDocs := decodeSingleDocument(raw)
	if errDocs != nil {
		return nil, errDocs
	}
	sum := sha256.Sum256(raw)
	return &configDocument{
		path:   path,
		raw:    raw,
		mode:   info.Mode().Perm(),
		doc:    doc,
		hash:   hex.EncodeToString(sum[:]),
		indent: detectIndent(raw),
	}, nil
}

// decodeSingleDocument rejects multi-document YAML: the writer would silently
// drop every document after the first.
func decodeSingleDocument(raw []byte) (*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	documents := make([]*yaml.Node, 0, 2)
	for {
		var node yaml.Node
		errDecode := decoder.Decode(&node)
		if errors.Is(errDecode, io.EOF) {
			break
		}
		if errDecode != nil {
			return nil, fmt.Errorf("parse config: %w", errDecode)
		}
		copyNode := node
		documents = append(documents, &copyNode)
	}
	if len(documents) == 0 {
		return nil, errors.New("config file is empty")
	}
	if len(documents) > 1 {
		return nil, fmt.Errorf("config file contains %d YAML documents; refusing to rewrite multi-document configs", len(documents))
	}
	return documents[0], nil
}

// detectIndent reads the nesting step from the first indented line. Files
// with no indentation, or with tabs, keep the 4-space default.
func detectIndent(raw []byte) int {
	for _, line := range bytes.Split(raw, []byte("\n")) {
		n := 0
		for _, c := range line {
			if c != ' ' {
				break
			}
			n++
		}
		if n > 0 && n < len(line) {
			return n
		}
	}
	return 4
}

func (c *configDocument) encode() ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(c.indent)
	if err := enc.Encode(c.doc); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	if errClose := enc.Close(); errClose != nil {
		return nil, fmt.Errorf("close encoder: %w", errClose)
	}
	return buf.Bytes(), nil
}

func (c *configDocument) providers() ([]providerRef, error) {
	root := documentRoot(c.doc)
	if root == nil || root.Kind != yaml.MappingNode {
		return nil, errors.New("config root is not a mapping")
	}
	var list *yaml.Node
	if apiKeys := mapLookup(root, "api-keys"); apiKeys != nil && apiKeys.Kind == yaml.MappingNode {
		list = mapLookup(apiKeys, "openai-compatibility")
	}
	if list == nil {
		list = mapLookup(root, "openai-compatibility")
	}
	if list == nil || list.Kind != yaml.SequenceNode {
		return []providerRef{}, nil
	}
	out := make([]providerRef, 0, len(list.Content))
	for itemIndex, item := range list.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		name := scalarValue(mapLookup(item, "name"))
		out = append(out, providerRef{index: itemIndex, name: name, node: item, models: mapLookup(item, "models")})
	}
	return out, nil
}

func providerKeys(p *yaml.Node) []string {
	if p == nil {
		return nil
	}
	var out []string
	add := func(key string) {
		if key != "" {
			out = append(out, key)
		}
	}
	if keys := mapLookup(p, "keys"); keys != nil && keys.Kind == yaml.SequenceNode {
		for _, entry := range keys.Content {
			if entry.Kind == yaml.MappingNode {
				add(scalarValue(mapLookup(entry, "api-key")))
				continue
			}
			add(scalarValue(entry))
		}
	}
	if len(out) > 0 {
		return out
	}
	if entries := mapLookup(p, "api-key-entries"); entries != nil && entries.Kind == yaml.SequenceNode {
		for _, entry := range entries.Content {
			add(scalarValue(mapLookup(entry, "api-key")))
		}
	}
	return out
}

func providerKey(p *yaml.Node) string {
	keys := providerKeys(p)
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

func providerHeaders(p *yaml.Node) map[string]string {
	headers := mapLookup(p, "headers")
	if headers == nil || headers.Kind != yaml.MappingNode {
		return nil
	}
	out := map[string]string{}
	for i := 0; i+1 < len(headers.Content); i += 2 {
		name := scalarValue(headers.Content[i])
		value := scalarValue(headers.Content[i+1])
		if name != "" && value != "" {
			out[name] = value
		}
	}
	return out
}

// providerProxyURL returns the proxy CPA would use for this provider's
// credentials: a per-key override wins, otherwise the group-level value
// applies. "direct"/"none" are keywords, not addresses - see httpClient.
func providerProxyURL(p *yaml.Node) string {
	if keys := mapLookup(p, "keys"); keys != nil && keys.Kind == yaml.SequenceNode {
		for _, entry := range keys.Content {
			if entry.Kind != yaml.MappingNode {
				continue
			}
			if proxy := scalarValue(mapLookup(entry, "proxy-url")); proxy != "" {
				return proxy
			}
		}
	}
	return scalarValue(mapLookup(p, "proxy-url"))
}

// ---------------------------------------------------------------------------
// report types
// ---------------------------------------------------------------------------

type FieldChange struct {
	Field  string `json:"field"`
	Before any    `json:"before,omitempty"`
	After  any    `json:"after,omitempty"`
}

type ModelChange struct {
	Name   string        `json:"name"`
	Alias  string        `json:"alias,omitempty"`
	Fields []FieldChange `json:"fields"`
}

type ProviderReport struct {
	Name        string        `json:"name"`
	Endpoint    string        `json:"models_path,omitempty"`
	Upstream    int           `json:"upstream_models"`
	Configured  int           `json:"configured_models"`
	Matched     int           `json:"matched"`
	Unmatched   []string      `json:"unmatched,omitempty"`
	BareEntries []string      `json:"bare_entries,omitempty"`
	Changed     int           `json:"changed_models"`
	FieldCount  int           `json:"changed_fields"`
	Changes     []ModelChange `json:"changes,omitempty"`
	Skipped     string        `json:"skipped,omitempty"`
	UpstreamErr string        `json:"upstream_error,omitempty"`
}

type RunReport struct {
	OK               bool             `json:"ok"`
	DryRun           bool             `json:"dry_run"`
	StartedAt        string           `json:"started_at"`
	DurationMS       int64            `json:"duration_ms"`
	ConfigPath       string           `json:"config_path"`
	ConfigHashBefore string           `json:"config_hash_before,omitempty"`
	ConfigHashAfter  string           `json:"config_hash_after,omitempty"`
	Mode             string           `json:"mode"`
	Fields           []string         `json:"fields"`
	Providers        []ProviderReport `json:"providers"`
	ChangedFields    int              `json:"changed_fields"`
	Written          bool             `json:"written"`
	Backup           string           `json:"backup,omitempty"`
	Mismatch         []string         `json:"unexpected_changes,omitempty"`
	Warnings         []string         `json:"warnings,omitempty"`
	Error            string           `json:"error,omitempty"`
	Retries          int              `json:"retries,omitempty"`
}

// ---------------------------------------------------------------------------
// merge engine
// ---------------------------------------------------------------------------

type syncOptions struct {
	DryRun   bool
	Provider string
}

func (p *pluginState) runSync(ctx context.Context, opts syncOptions) (*RunReport, error) {
	p.syncMu.Lock()
	defer p.syncMu.Unlock()

	started := time.Now().UTC()
	p.mu.Lock()
	cfg := p.cfg
	p.mu.Unlock()

	if opts.Provider != "" {
		cfg.Providers = []string{opts.Provider}
	}
	cfg = cfg.withDefaults()
	resolvedPath, errResolve := resolveConfigPath(cfg.ConfigPath)
	if errResolve != nil {
		return &RunReport{
			DryRun:    opts.DryRun,
			StartedAt: started.Format(time.RFC3339),
			Mode:      cfg.Mode,
			Fields:    append([]string(nil), cfg.Fields...),
			Error:     errResolve.Error(),
		}, errResolve
	}
	cfg.ConfigPath = resolvedPath
	report := &RunReport{
		DryRun:     opts.DryRun,
		StartedAt:  started.Format(time.RFC3339),
		ConfigPath: cfg.ConfigPath,
		Mode:       cfg.Mode,
		Fields:     append([]string(nil), cfg.Fields...),
	}

	doc, errLoad := loadConfigDocument(cfg.ConfigPath)
	if errLoad != nil {
		report.Error = errLoad.Error()
		return report, errLoad
	}
	report.ConfigHashBefore = doc.hash

	providers, errProviders := doc.providers()
	if errProviders != nil {
		report.Error = errProviders.Error()
		return report, errProviders
	}
	if len(providers) == 0 {
		report.Error = "no openai-compatibility providers found in config"
		return report, errors.New(report.Error)
	}

	changedTotal := 0
	selectedProviders := 0
	fetchedProviders := 0
	upstreamFailures := []string{}
	selectedIdx := map[int]bool{}
	for _, prov := range providers {
		if !cfg.wantsProvider(prov.name) {
			continue
		}
		selectedProviders++
		prep := ProviderReport{Name: prov.name}
		if isTruthy(mapLookup(prov.node, "disabled")) && !cfg.IncludeDisabled {
			prep.Skipped = "provider disabled (set include_disabled to sync it)"
			report.Providers = append(report.Providers, prep)
			continue
		}
		if prov.models == nil || prov.models.Kind != yaml.SequenceNode {
			prep.Skipped = "provider has no models list"
			report.Providers = append(report.Providers, prep)
			continue
		}
		if providerAliasesPresent(prov) {
			prep.Skipped = "model list uses yaml anchors/aliases; skipped for safety"
			report.Providers = append(report.Providers, prep)
			report.Warnings = append(report.Warnings, "yaml anchors/aliases in the model list of "+prov.name+"; that provider was skipped")
			continue
		}
		apiKeys := providerKeys(prov.node)
		if override := cfg.keyOverride(prov.name); override != "" {
			apiKeys = []string{override}
		}
		headers := providerHeaders(prov.node)
		proxyURL := providerProxyURL(prov.node)
		baseURL := scalarValue(mapLookup(prov.node, "base-url"))
		var upstream []upstreamModel
		var errFetch error
		for _, modelsPath := range cfg.modelsPathCandidates(prov.name) {
			upstream, errFetch = fetchUpstream(ctx, cfg, baseURL, apiKeys, headers, proxyURL, modelsPath)
			if errFetch == nil {
				prep.Endpoint = modelsPath
				break
			}
			var statusErr *upstreamStatusError
			if errors.As(errFetch, &statusErr) && (statusErr.Code == http.StatusNotFound || statusErr.Code == http.StatusMethodNotAllowed) {
				continue
			}
			break
		}
		if errFetch != nil {
			prep.UpstreamErr = errFetch.Error()
			upstreamFailures = append(upstreamFailures, prov.name)
			// Nothing can be filled without the catalog, but a metadata-less
			// entry stays invisible to CPA, so at least name it in the report.
			for _, modelNode := range prov.models.Content {
				if isBareModelEntry(modelNode) {
					prep.BareEntries = append(prep.BareEntries, modelIdent(modelNode))
				}
			}
			report.Providers = append(report.Providers, prep)
			continue
		}
		fetchedProviders++
		selectedIdx[prov.index] = true
		prep.Upstream = len(upstream)
		prep.Configured = len(prov.models.Content)
		index := buildUpstreamIndex(upstream)
		for _, modelNode := range prov.models.Content {
			if modelNode.Kind != yaml.MappingNode {
				continue
			}
			name := scalarValue(mapLookup(modelNode, "name"))
			alias := scalarValue(mapLookup(modelNode, "alias"))
			ident := name
			if ident == "" {
				ident = alias
			}
			bare := isBareModelEntry(modelNode)
			var match *upstreamModel
			if found, okMatch := index.lookup(name, alias); okMatch {
				prep.Matched++
				match = &found
			} else if !bare {
				prep.Unmatched = append(prep.Unmatched, ident)
				continue
			}
			if bare {
				prep.BareEntries = append(prep.BareEntries, ident)
			}
			var changes []FieldChange
			if match != nil {
				changes = applyUpstreamFields(modelNode, *match, cfg)
			}
			if bare {
				changes = append(changes, ensureMinimumMetadata(modelNode, match, cfg)...)
			}
			if len(changes) == 0 {
				continue
			}
			prep.Changed++
			prep.FieldCount += len(changes)
			prep.Changes = append(prep.Changes, ModelChange{Name: ident, Alias: alias, Fields: changes})
			changedTotal += len(changes)
		}
		report.Providers = append(report.Providers, prep)
	}

	for _, prep := range report.Providers {
		if len(prep.BareEntries) == 0 {
			continue
		}
		report.Warnings = append(report.Warnings, "provider "+prep.Name+": model entries with only a name ("+
			strings.Join(prep.BareEntries, ", ")+"); CPA does not surface those, give each one an alias and a display-name")
	}

	if selectedProviders == 0 {
		report.OK = false
		if len(cfg.Providers) > 0 {
			report.Error = "no provider matched the configured names: " + strings.Join(cfg.Providers, ", ")
		} else {
			report.Error = "no eligible openai-compatibility provider found in config"
		}
		report.DurationMS = time.Since(started).Milliseconds()
		p.storeReport(report)
		return report, errors.New(report.Error)
	}
	if len(upstreamFailures) > 0 {
		// One unreachable gateway must not block the others: failures are
		// reported per provider and their entries are left untouched.
		report.Warnings = append(report.Warnings, "upstream model list fetch failed for: "+strings.Join(upstreamFailures, ", "))
		if fetchedProviders == 0 {
			report.OK = false
			report.Error = "every selected upstream model list fetch failed; nothing written"
			report.ChangedFields = changedTotal
			report.DurationMS = time.Since(started).Milliseconds()
			p.storeReport(report)
			return report, errors.New(report.Error)
		}
	}
	if changedTotal == 0 {
		report.OK = true
		report.ChangedFields = 0
		report.DurationMS = time.Since(started).Milliseconds()
		p.storeReport(report)
		return report, nil
	}

	newRaw, errEncode := doc.encode()
	if errEncode != nil {
		report.Error = errEncode.Error()
		report.OK = false
		report.DurationMS = time.Since(started).Milliseconds()
		p.storeReport(report)
		return report, errEncode
	}
	if errValidate := validateSemanticDiff(doc.raw, newRaw, cfg, selectedIdx); errValidate != nil {
		report.Error = errValidate.Error()
		report.OK = false
		report.DurationMS = time.Since(started).Milliseconds()
		p.storeReport(report)
		return report, errValidate
	}
	sum := sha256.Sum256(newRaw)
	report.ConfigHashAfter = hex.EncodeToString(sum[:])
	report.ChangedFields = changedTotal
	report.OK = true

	if opts.DryRun {
		report.DurationMS = time.Since(started).Milliseconds()
		p.storeReport(report)
		return report, nil
	}

	backup, errWrite := writeConfigAtomic(cfg, doc, newRaw)
	if errWrite != nil {
		report.OK = false
		report.Error = errWrite.Error()
		report.DurationMS = time.Since(started).Milliseconds()
		p.storeReport(report)
		return report, errWrite
	}
	report.Written = true
	report.Backup = backup
	noteOwnWrite(report.ConfigHashAfter)
	if errHistory := recordHistory(report); errHistory != nil {
		const warning = "config written, but model metadata change history could not be saved"
		report.Warnings = append(report.Warnings, warning)
		fmt.Printf("[model-meta-sync] %s: %v\n", warning, errHistory)
	}
	report.DurationMS = time.Since(started).Milliseconds()
	p.storeReport(report)
	return report, nil
}

func applyUpstreamFields(model *yaml.Node, up upstreamModel, cfg Config) []FieldChange {
	changes := make([]FieldChange, 0, 4)
	for _, field := range cfg.Fields {
		target := up.valueFor(field)
		if target == nil {
			continue
		}
		switch field {
		case "display-name":
			current := mapLookup(model, "display-name")
			if current != nil && scalarValue(current) != "" && !cfg.overwrites("display-name") {
				continue
			}
			value := target.(string)
			if current != nil && scalarValue(current) == value {
				continue
			}
			changes = append(changes, FieldChange{Field: field, Before: scalarValue(current), After: value})
			setMapValue(model, "display-name", newScalar(value, "!!str"))
		case "max-context-length":
			current := mapLookup(model, "max-context-length")
			existing, _ := strconv.ParseInt(scalarValue(current), 10, 64)
			if existing > 0 && !cfg.overwrites("max-context-length") {
				continue
			}
			value := target.(int64)
			if existing == value {
				continue
			}
			changes = append(changes, FieldChange{Field: field, Before: existing, After: value})
			setMapValue(model, "max-context-length", newScalar(strconv.FormatInt(value, 10), "!!int"))
		case "input-modalities", "output-modalities":
			current := mapLookup(model, field)
			existing := scalarSeq(current)
			if len(existing) > 0 && !cfg.overwrites(field) {
				continue
			}
			value := target.([]string)
			if sameStrings(existing, value) {
				continue
			}
			changes = append(changes, FieldChange{Field: field, Before: existing, After: value})
			setMapValue(model, field, newStringSeq(value))
		case "thinking":
			current := mapLookup(model, "thinking")
			existingLevels := scalarSeq(mapLookup(current, "levels"))
			if current != nil && current.Kind == yaml.MappingNode && len(existingLevels) > 0 && !cfg.overwrites("thinking") {
				continue
			}
			if current != nil && current.Kind == yaml.ScalarNode && current.Tag == "!!null" {
				current = nil
			}
			value := target.([]string)
			if sameStrings(existingLevels, value) {
				continue
			}
			changes = append(changes, FieldChange{Field: "thinking.levels", Before: existingLevels, After: value})
			thinking := current
			if thinking == nil || thinking.Kind != yaml.MappingNode {
				thinking = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			}
			setMapValue(thinking, "levels", newStringSeq(value))
			setMapValue(model, "thinking", thinking)
		}
	}
	return changes
}

// isBareModelEntry reports whether a configured model entry carries nothing
// but its upstream model name: no alias and no metadata at all.
//
// CPA does not surface such an entry: it is addressed by alias, so with none
// the model never reaches the catalog. Requests for that name are then routed
// to whichever other provider declares the same alias and fail there with an
// unrelated upstream error — the failure mode that looks like a gateway bug
// weeks after the entry was written. The sync therefore never leaves one
// behind.
func isBareModelEntry(model *yaml.Node) bool {
	if model == nil || model.Kind != yaml.MappingNode {
		return false
	}
	if scalarValue(mapLookup(model, "alias")) != "" {
		return false
	}
	for i := 0; i+1 < len(model.Content); i += 2 {
		if model.Content[i].Value != "name" {
			return false
		}
	}
	return scalarValue(mapLookup(model, "name")) != ""
}

// modelIdent names a model entry the way reports and warnings refer to it.
func modelIdent(model *yaml.Node) string {
	if name := scalarValue(mapLookup(model, "name")); name != "" {
		return name
	}
	return scalarValue(mapLookup(model, "alias"))
}

// ensureMinimumMetadata gives a bare entry the smallest set CPA needs to list
// it: an alias (CPA addresses models by alias) and a display name. `upstream`
// is nil when the entry is not in the gateway catalog; the entry's own name is
// then the display name, which is still far better than staying invisible.
func ensureMinimumMetadata(model *yaml.Node, upstream *upstreamModel, cfg Config) []FieldChange {
	changes := make([]FieldChange, 0, 2)
	name := scalarValue(mapLookup(model, "name"))
	if alias := scalarValue(mapLookup(model, "alias")); alias == "" && name != "" {
		changes = append(changes, FieldChange{Field: "alias", Before: "", After: name})
		setMapValue(model, "alias", newScalar(name, "!!str"))
	}
	if !cfg.hasField("display-name") {
		return changes
	}
	if current := scalarValue(mapLookup(model, "display-name")); current != "" {
		return changes
	}
	value := name
	if upstream != nil {
		if upstreamName, ok := upstream.valueFor("display-name").(string); ok && upstreamName != "" {
			value = upstreamName
		}
	}
	if value == "" {
		return changes
	}
	changes = append(changes, FieldChange{Field: "display-name", Before: "", After: value})
	setMapValue(model, "display-name", newScalar(value, "!!str"))
	return changes
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// validation
// ---------------------------------------------------------------------------

func validateSemanticDiff(oldRaw, newRaw []byte, cfg Config, allowedProviders map[int]bool) error {
	var oldMap, newMap map[string]any
	if err := yaml.Unmarshal(oldRaw, &oldMap); err != nil {
		return fmt.Errorf("re-parse original config: %w", err)
	}
	if err := yaml.Unmarshal(newRaw, &newMap); err != nil {
		return fmt.Errorf("encode produced invalid yaml: %w", err)
	}
	paths := make([]string, 0, 32)
	collectDiff("", oldMap, newMap, &paths, 0)
	allowed := map[string]bool{
		"display-name":       cfg.hasField("display-name"),
		"max-context-length": cfg.hasField("max-context-length"),
		"input-modalities":   cfg.hasField("input-modalities"),
		"output-modalities":  cfg.hasField("output-modalities"),
		"thinking":           cfg.hasField("thinking"),
		// An alias may only ever be added as the entry's own model name; see
		// aliasEqualsName below.
		"alias": true,
	}
	unexpected := make([]string, 0)
	for _, path := range paths {
		if !pathAllowed(path, allowed, allowedProviders) {
			unexpected = append(unexpected, path)
			continue
		}
		if strings.HasSuffix(path, ".alias") && !aliasEqualsName(newMap, path) {
			unexpected = append(unexpected, path)
		}
	}
	if len(unexpected) > 0 {
		sort.Strings(unexpected)
		return fmt.Errorf("refusing to write: unexpected config changes: %s", strings.Join(unexpected, ", "))
	}
	return nil
}

// aliasEqualsName reports whether the change at path only gave a model entry
// its own name as the alias, which is what makes a bare entry visible to CPA.
// Anything else at an alias path is a real rename and must be rejected.
func aliasEqualsName(root map[string]any, path string) bool {
	parts := strings.Split(path, ".")
	var cur any = root
	for _, part := range parts[:len(parts)-1] {
		switch typed := cur.(type) {
		case map[string]any:
			next, ok := typed[part]
			if !ok {
				return false
			}
			cur = next
		case []any:
			idx, errIndex := strconv.Atoi(part)
			if errIndex != nil || idx < 0 || idx >= len(typed) {
				return false
			}
			cur = typed[idx]
		default:
			return false
		}
	}
	model, ok := cur.(map[string]any)
	if !ok {
		return false
	}
	alias, _ := model["alias"].(string)
	name, _ := model["name"].(string)
	return name != "" && alias == name
}

func pathAllowed(path string, allowed map[string]bool, allowedProviders map[int]bool) bool {
	parts := strings.Split(path, ".")
	if len(parts) < 5 {
		return false
	}
	// Legacy: openai-compatibility.<provider>.<models>.<model>.<field>[.<sub>]
	// v8:     api-keys.openai-compatibility.<provider>.<models>.<model>.<field>[.<sub>]
	base := 0
	if len(parts) >= 2 && parts[0] == "api-keys" && parts[1] == "openai-compatibility" {
		base = 2
	} else if parts[0] == "openai-compatibility" {
		base = 1
	} else {
		return false
	}
	if base+3 >= len(parts) {
		return false
	}
	providerIndex, errProvider := strconv.Atoi(parts[base])
	if errProvider != nil || !allowedProviders[providerIndex] {
		return false
	}
	if parts[base+1] != "models" {
		return false
	}
	if _, errModel := strconv.Atoi(parts[base+2]); errModel != nil {
		return false
	}
	field := parts[base+3]
	if !allowed[field] {
		return false
	}
	rest := parts[base+4:]
	if len(rest) == 0 {
		return true
	}
	if field != "thinking" {
		return false
	}
	if len(rest) == 1 && rest[0] == "levels" {
		return true
	}
	return len(rest) == 2 && rest[0] == "levels" && isInteger(rest[1])
}

// providerAliasesPresent reports whether this provider's model list relies on
// YAML anchors or aliases. Rewriting a shared node would leak changes across
// provider boundaries, so that provider is skipped instead of rewritten.
func providerAliasesPresent(provider providerRef) bool {
	models := provider.models
	if models == nil {
		return false
	}
	if models.Kind == yaml.AliasNode || models.Anchor != "" {
		return true
	}
	if models.Kind != yaml.SequenceNode {
		return false
	}
	for _, item := range models.Content {
		if item.Kind == yaml.AliasNode || item.Anchor != "" {
			return true
		}
		if item.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i+1 < len(item.Content); i += 2 {
			if item.Content[i+1].Kind == yaml.AliasNode || item.Content[i+1].Anchor != "" {
				return true
			}
		}
	}
	return false
}

// isTruthy interprets a YAML boolean the way YAML 1.1/1.2 parsers do.
func isTruthy(node *yaml.Node) bool {
	if node == nil {
		return false
	}
	if node.Tag == "!!bool" {
		return node.Value == "true" || node.Value == "True" || node.Value == "TRUE"
	}
	switch node.Value {
	case "true", "True", "TRUE", "yes", "Yes", "YES", "on", "On", "ON":
		return true
	}
	return false
}

func collectDiff(prefix string, oldVal, newVal any, out *[]string, depth int) {
	if depth > 12 {
		*out = append(*out, prefix)
		return
	}
	switch oldTyped := oldVal.(type) {
	case map[string]any:
		newTyped, ok := newVal.(map[string]any)
		if !ok {
			*out = append(*out, prefix)
			return
		}
		keys := make([]string, 0, len(oldTyped)+len(newTyped))
		seen := map[string]bool{}
		for key := range oldTyped {
			keys = append(keys, key)
			seen[key] = true
		}
		for key := range newTyped {
			if !seen[key] {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			oldChild, okOld := oldTyped[key]
			newChild, okNew := newTyped[key]
			if !okOld || !okNew {
				*out = append(*out, joinPath(prefix, key))
				continue
			}
			collectDiff(joinPath(prefix, key), oldChild, newChild, out, depth+1)
		}
	case []any:
		newTyped, ok := newVal.([]any)
		if !ok || len(newTyped) != len(oldTyped) {
			*out = append(*out, prefix)
			return
		}
		for i := range oldTyped {
			collectDiff(prefix+"."+strconv.Itoa(i), oldTyped[i], newTyped[i], out, depth+1)
		}
	default:
		if !sameScalar(oldVal, newVal) {
			*out = append(*out, prefix)
		}
	}
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func sameScalar(a, b any) bool {
	switch av := a.(type) {
	case int:
		switch bv := b.(type) {
		case int:
			return av == bv
		case int64:
			return int64(av) == bv
		}
	case int64:
		switch bv := b.(type) {
		case int:
			return av == int64(bv)
		case int64:
			return av == bv
		}
	case string:
		if bv, ok := b.(string); ok {
			return av == bv
		}
	case bool:
		if bv, ok := b.(bool); ok {
			return av == bv
		}
	case nil:
		return b == nil
	}
	return fmt.Sprintf("%v", a) == fmt.Sprintf("%v", b)
}

// ---------------------------------------------------------------------------
// atomic write
// ---------------------------------------------------------------------------

func writeConfigAtomic(cfg Config, doc *configDocument, newRaw []byte) (string, error) {
	// Re-read right before writing: never clobber a concurrent management save.
	current, errRead := os.ReadFile(cfg.ConfigPath)
	if errRead != nil {
		return "", fmt.Errorf("re-read config: %w", errRead)
	}
	sum := sha256.Sum256(current)
	if hex.EncodeToString(sum[:]) != doc.hash {
		return "", errors.New("config changed while syncing; retry")
	}
	backup := fmt.Sprintf("%s.bak-modelmetasync-%s", cfg.ConfigPath, time.Now().Format("20060102-150405.000000"))
	// Two writes in the same microsecond must not share a name: the second would
	// overwrite the first and the original file would be lost.
	for n := 1; ; n++ {
		if _, errStat := os.Stat(backup); errors.Is(errStat, os.ErrNotExist) {
			break
		}
		backup = fmt.Sprintf("%s.bak-modelmetasync-%s-%d", cfg.ConfigPath, time.Now().Format("20060102-150405.000000"), n)
	}
	if errCopy := os.WriteFile(backup, current, doc.mode); errCopy != nil {
		return "", fmt.Errorf("write backup: %w", errCopy)
	}
	dir := filepath.Dir(cfg.ConfigPath)
	staged, errTemp := os.CreateTemp(dir, ".config-modelmetasync-*.yaml")
	if errTemp != nil {
		return "", fmt.Errorf("create staging config: %w", errTemp)
	}
	stagedName := staged.Name()
	defer func() { _ = os.Remove(stagedName) }()
	if _, errWrite := staged.Write(newRaw); errWrite != nil {
		_ = staged.Close()
		return "", fmt.Errorf("write staging config: %w", errWrite)
	}
	if errChmod := staged.Chmod(doc.mode); errChmod != nil {
		_ = staged.Close()
		return "", fmt.Errorf("chmod staging config: %w", errChmod)
	}
	if errSync := staged.Sync(); errSync != nil {
		_ = staged.Close()
		return "", fmt.Errorf("sync staging config: %w", errSync)
	}
	if errClose := staged.Close(); errClose != nil {
		return "", fmt.Errorf("close staging config: %w", errClose)
	}
	// Write in place: CPA watches the config file inode (inotify on the path's
	// inode), so an atomic rename surfaces only as Rename/Remove and never fires
	// the hot reload. A staged copy is kept for automatic recovery.
	if errInPlace := writeFileInPlace(cfg.ConfigPath, newRaw, doc.mode); errInPlace != nil {
		if stagedBytes, errStageRead := os.ReadFile(stagedName); errStageRead == nil {
			_ = writeFileInPlace(cfg.ConfigPath, stagedBytes, doc.mode)
		}
		return "", fmt.Errorf("replace config: %w", errInPlace)
	}
	if dirFile, errOpen := os.Open(dir); errOpen == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	pruneBackups(cfg.ConfigPath, cfg.BackupKeep)
	return backup, nil
}

func writeFileInPlace(path string, data []byte, mode os.FileMode) error {
	handle, errOpen := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, mode)
	if errOpen != nil {
		return errOpen
	}
	if _, errWrite := handle.Write(data); errWrite != nil {
		_ = handle.Close()
		return errWrite
	}
	if errSync := handle.Sync(); errSync != nil {
		_ = handle.Close()
		return errSync
	}
	return handle.Close()
}

func pruneBackups(configPath string, keep int) {
	dir := filepath.Dir(configPath)
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		return
	}
	prefix := filepath.Base(configPath) + ".bak-modelmetasync-"
	matches := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		// Deployment backups are the rollback anchor; never prune them here.
		if strings.HasPrefix(name, prefix+"deploy-") {
			continue
		}
		matches = append(matches, name)
	}
	if len(matches) <= keep {
		return
	}
	sort.Strings(matches)
	for _, name := range matches[:len(matches)-keep] {
		_ = os.Remove(filepath.Join(dir, name))
	}
}

func isInteger(raw string) bool {
	if raw == "" {
		return false
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
