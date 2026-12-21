package i18n

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNormalizeLanguage(t *testing.T) {
	assert.Equal(t, "zh-CN", NormalizeLanguage("zh"))
	assert.Equal(t, "zh-CN", NormalizeLanguage("zh_CN"))
	assert.Equal(t, "zh-CN", NormalizeLanguage(" ZH-cn "))
	assert.Equal(t, "en-US", NormalizeLanguage("en"))
	assert.Equal(t, "en-US", NormalizeLanguage("en_us"))
	assert.Equal(t, "en-US", NormalizeLanguage("EN-US"))
	for _, lang := range []string{"ja-JP", "ko-KR", "th-TH", "ru-RU"} {
		assert.Equal(t, lang, NormalizeLanguage(lang))
		assert.Equal(t, lang, NormalizeLanguage(lang[:2]))
		assert.Equal(t, lang, NormalizeLanguage(lang[:2]+"_"+lang[3:]))
	}
	assert.Empty(t, NormalizeLanguage("ja/../en"))
	assert.Equal(t, "", NormalizeLanguage("fr"))
	assert.Equal(t, "", NormalizeLanguage(""))
}

func TestConfiguredLanguageEnvOrder(t *testing.T) {
	t.Setenv("LANGUAGE", "")
	t.Setenv("OS_LANG", "zh-CN")
	assert.Equal(t, "zh-CN", ConfiguredLanguage())

	t.Setenv("LANGUAGE", "en-US")
	assert.Equal(t, "en-US", ConfiguredLanguage())
}
