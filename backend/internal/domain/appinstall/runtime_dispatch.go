package appinstall

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"backend/internal/appruntime"
)

func (s *Service) prepareCandidate(ctx context.Context, release string, b Bundle, appID string, log io.Writer) error {
	if run := mcpRunFrom(ctx); run != nil {
		if err := run.refresh(ctx); err != nil {
			return err
		}
		if err := validateMCPConfiguration(b.Configuration); err != nil {
			return err
		}
	}
	writer := newRedactingWriter(log, configurationSecrets(b.Configuration, nil))
	defer writer.Flush()
	return Prepare(ctx, s.options.Tools, release, b, appID, writer)
}

func (s *Service) startCandidate(ctx context.Context, release string, b Bundle, appID string, environment map[string]string, log io.Writer) (*appruntime.Process, int, error) {
	if run := mcpRunFrom(ctx); run != nil {
		if err := run.refresh(ctx); err != nil {
			return nil, 0, err
		}
		if err := validateMCPConfiguration(b.Configuration); err != nil {
			return nil, 0, err
		}
	}
	writer := newRedactingWriter(log, configurationSecrets(b.Configuration, environment))
	return StartCandidate(ctx, s.options.Tools, release, b, appID, environment, writer)
}

// Upstream exposes only the loopback port of a validated, running App.
func (s *Service) Upstream(id string) (*url.URL, http.Header, error) {
	port, err := s.Resolve(id)
	if err != nil {
		return nil, nil, err
	}
	return &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)}, http.Header{}, nil
}

func (s *Service) redactConfigurationLogs(id, release, text string) string {
	reference, err := os.ReadFile(filepath.Join(s.options.Root, id, "logs", release+".configuration"))
	if os.IsNotExist(err) {
		return text
	}
	if err != nil {
		return "App configuration logs unavailable"
	}
	configuration, err := s.configurationForRef(string(reference), id)
	if err != nil {
		return "App configuration logs unavailable"
	}
	for _, variable := range configuration.Environment {
		if variable.Secret && variable.Value != nil && *variable.Value != "" {
			text = strings.ReplaceAll(text, *variable.Value, "[redacted]")
		}
	}
	return text
}

func configurationSecrets(c *DeploymentConfiguration, platform map[string]string) []string {
	values := []string{}
	if c != nil {
		for _, v := range c.Environment {
			if v.Secret && v.Value != nil && *v.Value != "" {
				values = append(values, *v.Value)
			}
		}
	}
	for key, value := range platform {
		if value != "" && (strings.Contains(key, "TOKEN") || strings.Contains(key, "KEY") || strings.Contains(key, "SECRET") || strings.Contains(key, "PASSWORD")) {
			values = append(values, value)
		}
	}
	return values
}
