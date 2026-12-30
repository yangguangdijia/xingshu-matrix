// Package i18n provides opt-in locale and message lookup for internal callers.
// It does not read request headers, persist preferences, or translate API responses.
package i18n

import "strings"

// Locale is a canonical language identifier supported by the internal catalog.
type Locale string

const (
	Chinese Locale = "zh-CN"
	English Locale = "en-US"
	Default Locale = Chinese
)

// Supported returns the canonical selectable locales in display-independent order.
func Supported() []Locale {
	return []Locale{Chinese, English}
}

// Resolve selects a locale from one explicit preference. This is not an
// Accept-Language parser: lists, weights, wildcards, and other tags are unknown.
// An absent or unknown preference returns Chinese and false.
func Resolve(preference string) (locale Locale, recognized bool) {
	switch strings.ToLower(strings.TrimSpace(preference)) {
	case "zh", "zh-cn":
		return Chinese, true
	case "en", "en-us":
		return English, true
	default:
		return Default, false
	}
}
