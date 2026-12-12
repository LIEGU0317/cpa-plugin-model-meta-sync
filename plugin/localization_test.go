package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestChangelogFollowsCPALanguage(t *testing.T) {
	page := string(changelogPage)
	for _, needle := range []string{
		`data-i18n="managementKey"`,
		`data-i18n="viewHistory"`,
		`data-i18n-aria-label="pagerLabel"`,
		`data-i18n-aria-label="historyLabel"`,
	} {
		if !strings.Contains(page, needle) {
			t.Errorf("changelog page is missing localization hook %q", needle)
		}
	}

	script := string(changelogScript)
	for _, needle := range []string{
		"cli-proxy-language",
		"localStorage.getItem(cpaLanguageKey)",
		"parsed?.state?.language",
		"window.addEventListener('storage'",
		"'zh-CN'",
		"en:",
		"Intl.DateTimeFormat",
		"renderHistory(true)",
	} {
		if !strings.Contains(script, needle) {
			t.Errorf("changelog script is missing language-following behavior %q", needle)
		}
	}
}

func TestStoreRegistryHasBilingualLocales(t *testing.T) {
	raw, err := os.ReadFile("../store/registry-entry.json")
	if err != nil {
		t.Fatal(err)
	}
	var entry struct {
		Locales map[string]struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"locales"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatal(err)
	}
	for _, locale := range []string{"en", "zh-CN"} {
		item, ok := entry.Locales[locale]
		if !ok || strings.TrimSpace(item.Name) == "" || strings.TrimSpace(item.Description) == "" {
			t.Errorf("store locale %q must have a name and description", locale)
		}
	}
}
