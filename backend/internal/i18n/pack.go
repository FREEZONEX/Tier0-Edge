package i18n

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func ReadPack(lang string) ([]byte, error) {
	filename := strings.ReplaceAll(lang, "-", "_") + ".json"
	for _, base := range []string{
		filepath.Join("etc", "i18n"),
		filepath.Join("backend", "etc", "i18n"),
	} {
		data, err := os.ReadFile(filepath.Join(base, filename))
		if err == nil {
			return data, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return nil, os.ErrNotExist
}

// ReadLabels loads required templates from a shipped UI language pack.
func ReadLabels(lang, prefix string, keys ...string) (map[string]string, error) {
	raw, err := ReadPack(lang)
	if err != nil {
		return nil, err
	}
	var pack map[string]string
	if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), &pack); err != nil {
		return nil, err
	}
	labels := make(map[string]string, len(keys))
	for _, key := range keys {
		value := pack[prefix+key]
		if value == "" {
			return nil, fmt.Errorf("missing %s label %s%s", lang, prefix, key)
		}
		labels[key] = value
	}
	return labels, nil
}
