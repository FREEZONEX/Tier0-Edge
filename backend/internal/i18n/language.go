package i18n

import (
	"os"
	"strings"
)

// ConfiguredLanguage is the platform UI language for users without a saved preference.
func ConfiguredLanguage() string {
	for _, key := range []string{"LANGUAGE", "OS_LANG"} {
		if lang := NormalizeLanguage(os.Getenv(key)); lang != "" {
			return lang
		}
	}
	return "en-US"
}

func NormalizeLanguage(lang string) string {
	switch strings.ToLower(strings.ReplaceAll(strings.TrimSpace(lang), "_", "-")) {
	case "zh", "zh-cn":
		return "zh-CN"
	case "en", "en-us":
		return "en-US"
	case "ja", "ja-jp":
		return "ja-JP"
	case "ko", "ko-kr":
		return "ko-KR"
	case "th", "th-th":
		return "th-TH"
	case "ru", "ru-ru":
		return "ru-RU"
	default:
		return ""
	}
}
