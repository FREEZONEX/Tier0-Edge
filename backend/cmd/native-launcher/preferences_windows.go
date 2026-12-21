package main

import (
	"backend/internal/nativeui"

	"golang.org/x/sys/windows/registry"
)

const managerPreferences = `Software\Tier0\NativeUI`

func managerLanguage() string {
	if desktopEdge() {
		// The package site selects Edge's language independently of old user preferences.
		return nativeui.DefaultLanguage()
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, managerPreferences, registry.QUERY_VALUE)
	if err != nil {
		return nativeui.DefaultLanguage()
	}
	defer key.Close()
	language, _, _ := key.GetStringValue("Language")
	if language == "zh-CN" || language == "en" {
		return language
	}
	return nativeui.DefaultLanguage()
}
