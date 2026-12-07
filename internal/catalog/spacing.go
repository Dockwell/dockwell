// SPDX-License-Identifier: AGPL-3.0-only

package catalog

import (
	"fmt"
	"unicode"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
)

// Use the same Unicode scripts and decimal category as the panel catalog check.
func chineseBoundary(a, b rune) bool {
	cjk := []*unicode.RangeTable{unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Bopomofo}
	latinOrDigit := []*unicode.RangeTable{unicode.Latin, unicode.Nd}
	return unicode.In(a, cjk...) && unicode.In(b, latinOrDigit...) ||
		unicode.In(a, latinOrDigit...) && unicode.In(b, cjk...)
}

func checkChineseSpacing(words *catalogv1.Translation) error {
	for _, field := range []struct{ name, value string }{
		{"summary", words.GetSummary()}, {"description", words.GetDescription()}, {"readme", words.GetReadme()},
	} {
		var previous rune
		for _, current := range field.value {
			if chineseBoundary(previous, current) {
				return fmt.Errorf("translations.zh-CN.%s needs a space at %q", field.name, string([]rune{previous, current}))
			}
			previous = current
		}
	}
	return nil
}
