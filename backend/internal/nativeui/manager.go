package nativeui

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ManagerSnapshot is the shared, read-only desktop presentation model. Neither
// desktop frontend needs credentials or an HTTP management listener.
type ManagerSnapshot struct {
	Progress
	Product   string          `json:"product"`
	Version   string          `json:"version"`
	Revision  uint32          `json:"revision,omitempty"`
	Root      string          `json:"root"`
	URL       string          `json:"url"`
	Selected  ServiceProgress `json:"selected"`
	Endpoint  string          `json:"endpoint"`
	Log       string          `json:"log"`
	LogFile   string          `json:"logFile"`
	Language  string          `json:"language"`
	StateText string          `json:"stateText"`
	Notice    string          `json:"notice"`
}

func StateLabel(state string, language ...string) string {
	lang := "en"
	if len(language) > 0 {
		lang = language[0]
	}
	if _, ok := managerText["state_"+state]; ok {
		return Text(lang, "state_"+state)
	}
	return state
}

func Manager(root, program, product, selected string, p Progress, language ...string) ManagerSnapshot {
	return manager(root, program, product, selected, p, true, language...)
}

func ManagerStatus(root, program, product string, p Progress, language string) ManagerSnapshot {
	return manager(root, program, product, "backend", p, false, language)
}

func manager(root, program, product, selected string, p Progress, includeLogs bool, language ...string) ManagerSnapshot {
	lang := "en"
	if len(language) > 0 {
		lang = NormalizeLanguage(language[0])
	}
	m := ManagerSnapshot{Progress: p, Product: product, Root: root, Version: "dev", Language: lang}
	// Presentation must never rewrite the supervisor's progress or diagnostics.
	m.Services = append([]ServiceProgress(nil), p.Services...)
	for i := range m.Services {
		if _, ok := managerText["service_"+m.Services[i].ID]; ok {
			m.Services[i].Label = Text(lang, "service_"+m.Services[i].ID)
		}
	}
	settings := map[string]string{}
	if b, e := os.ReadFile(filepath.Join(root, "state", "environment.json")); e == nil {
		_ = json.Unmarshal(b, &settings)
	}
	var ports struct {
		Offset int `json:"offset"`
	}
	if b, e := os.ReadFile(filepath.Join(root, "state", "ports.json")); e == nil {
		if json.Unmarshal(b, &ports) != nil || ports.Offset < 0 || ports.Offset > 40000 {
			ports.Offset = 0
		}
	}
	port := strconv.Itoa(18080 + ports.Offset)
	if n, e := strconv.Atoi(settings["NATIVE_HTTP_PORT"]); e == nil && n > 0 && n < 65536 {
		port = strconv.Itoa(n)
	}
	m.URL = "http://127.0.0.1:" + port
	var manifest struct {
		ProductVersion string `json:"productVersion"`
		PackageVersion string `json:"packageVersion"`
		Revision       uint32 `json:"revision"`
	}
	if b, e := os.ReadFile(filepath.Join(program, "package.json")); e == nil && json.Unmarshal(b, &manifest) == nil && manifest.ProductVersion != "" {
		m.Version = manifest.ProductVersion
		m.Revision = manifest.Revision
		if manifest.PackageVersion != "" {
			m.Version = manifest.PackageVersion
		}
	}
	for _, s := range m.Services {
		if s.ID == selected {
			m.Selected = s
			break
		}
	}
	if m.Selected.ID == "" && len(m.Services) > 0 {
		m.Selected = m.Services[0]
	}
	id := m.Selected.ID
	m.Endpoint = "—"
	if port, ok := map[string]int{"postgres": 15432, "nats": 14222, "mqtt": 11883, "fleet": 19732}[id]; ok {
		m.Endpoint = "127.0.0.1:" + strconv.Itoa(port+ports.Offset)
	}
	switch id {
	case "backend":
		m.Endpoint = m.URL
	case "opcua", "modbus", "executor":
		m.Endpoint = Text(lang, "local_ipc")
	case "apps":
		m.Endpoint = Text(lang, "per_app")
	}
	// Only names from the fixed service registry can resolve a log file.
	logID := map[string]string{"backend": "backend", "postgres": "postgres", "nats": "nats", "mqtt": "mqtt", "fleet": "fleet", "opcua": "opcua", "modbus": "modbus", "executor": "executor", "apps": "backend"}[id]
	if includeLogs && logID != "" {
		m.LogFile = filepath.Join(root, "logs", logID+".log")
		m.Log = logTail(m.LogFile, settings, lang)
	}
	m.StateText = StateLabel(m.Selected.State, lang)
	if p.Error != "" {
		m.Notice = Text(lang, "error_prefix") + p.Error
	} else if m.Selected.State == "failed" && m.Selected.Message != "" {
		m.Notice = Text(lang, "error_prefix") + m.Selected.Message
	} else {
		switch p.Phase {
		case "starting":
			m.Notice = Text(lang, "notice_starting")
		case "stopping":
			m.Notice = Text(lang, "stopping")
		case "stopped":
			m.Notice = Text(lang, "notice_stopped")
		case "failed":
			m.Notice = Text(lang, "startup_failed")
		case "unknown":
			m.Notice = Text(lang, "no_status")
		}
	}
	return m
}

var desktopCredential = regexp.MustCompile(`(?i)((?:password|secret|token|authorization|api[_-]?key)["']?\s*[:=]\s*["']?)([^\r\n,}]+)`)
var desktopURLCredential = regexp.MustCompile(`(\w+://)[^\s/@]+:[^\s/@]+@`)

func logTail(path string, settings map[string]string, language string) string {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return Text(language, "log_empty")
	}
	if err != nil {
		return Text(language, "log_read_error") + err.Error()
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Text(language, "log_stat_error")
	}
	const limit int64 = 32 * 1024
	offset := max(int64(0), info.Size()-limit)
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return Text(language, "log_seek_error")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return Text(language, "log_recent_error")
	}
	lines := strings.Split(strings.ToValidUTF8(string(b), "�"), "\n")
	if offset > 0 && len(lines) > 1 {
		lines = lines[1:]
	}
	if len(lines) > 100 {
		lines = lines[len(lines)-100:]
	}
	text := strings.TrimSpace(strings.Join(lines, "\n"))
	for k, v := range settings {
		if len(v) >= 6 && (strings.Contains(k, "PASSWORD") || strings.Contains(k, "SECRET") || strings.Contains(k, "TOKEN") || strings.HasSuffix(k, "_KEY")) {
			text = strings.ReplaceAll(text, v, "[redacted]")
		}
	}
	text = desktopCredential.ReplaceAllString(text, "${1}[redacted]")
	text = desktopURLCredential.ReplaceAllString(text, "${1}[redacted]@")
	if text == "" {
		return Text(language, "log_empty")
	}
	return text
}

func (m ManagerSnapshot) Summary() string {
	n := 0
	for _, s := range m.Services {
		if s.State == "ready" || s.State == "running" {
			n++
		}
	}
	if m.Phase == "ready" {
		return fmt.Sprintf(Text(m.Language, "summary_running"), n, len(m.Services))
	}
	return StateLabel(m.Phase, m.Language)
}
