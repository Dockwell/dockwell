// SPDX-License-Identifier: AGPL-3.0-only

package catalog

import (
	"strings"
	"testing"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
)

func TestCheckWordsChecksChineseTranslations(t *testing.T) {
	t.Parallel()
	words := &catalogv1.Translation{Summary: "添加 DNS", Description: "端口 8080", Readme: "请访问 HTTPS。"}
	entry := &catalogv1.Entry{Translations: map[string]*catalogv1.Translation{"zh-CN": words}}
	if err := CheckWords(entry); err != nil {
		t.Fatal(err)
	}
	words.Description = "端口8080"
	if err := CheckWords(entry); err == nil || !strings.Contains(err.Error(), "translations.zh-CN.description") {
		t.Errorf("CheckWords = %v, want a Chinese spacing error", err)
	}
}
