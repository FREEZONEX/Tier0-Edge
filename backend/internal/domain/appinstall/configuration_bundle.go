package appinstall

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Cloud exports deployment scopes, while the local editor expresses execution
// stages. Production overrides all; preview-only declarations are irrelevant to
// an installed production App. Secrets are runtime-only unless explicitly edited.
func inspectConfiguration(b Bundle) (*DeploymentConfiguration, error) {
	c := &DeploymentConfiguration{Name: b.Name, Description: b.Description, Environment: []EnvironmentVariable{}, Volumes: []Volume{}}
	prefix := ""
	if b.root != "." {
		prefix = b.root + "/"
	}
	values := map[string]EnvironmentVariable{}
	var declarations struct {
		FormatVersion int `json:"formatVersion"`
		Variables     []struct {
			Name   string `json:"name"`
			Scope  string `json:"scope"`
			Secret bool   `json:"secret"`
		} `json:"variables"`
	}
	for _, file := range b.files {
		rel := strings.TrimPrefix(file.Name, prefix)
		if rel != "artifact.toml" && rel != "environment.json" {
			continue
		}
		raw, err := readSmall(file)
		if err != nil {
			return nil, err
		}
		if rel == "environment.json" {
			if json.Unmarshal(raw, &declarations) != nil || declarations.FormatVersion != 1 {
				return nil, errors.New("environment.json requires formatVersion=1")
			}
			continue
		}
		var artifact struct {
			Services []struct {
				Production struct {
					Build struct {
						Env map[string]string `toml:"env"`
					} `toml:"build"`
					Run struct {
						Env map[string]string `toml:"env"`
					} `toml:"run"`
				} `toml:"production"`
			} `toml:"services"`
		}
		if toml.Unmarshal(raw, &artifact) != nil {
			return nil, errors.New("invalid artifact environment configuration")
		}
		for _, service := range artifact.Services {
			for _, entry := range []struct {
				scope string
				vars  map[string]string
			}{{"build", service.Production.Build.Env}, {"runtime", service.Production.Run.Env}} {
				for key, value := range entry.vars {
					if reservedEnvironment(key) {
						continue
					}
					text := value
					values[entry.scope+"/"+key] = EnvironmentVariable{Key: key, Value: &text, Scope: entry.scope}
				}
			}
		}
	}
	picked := map[string]struct {
		scope  string
		secret bool
	}{}
	for _, variable := range declarations.Variables {
		if !environmentKey.MatchString(variable.Name) {
			return nil, errors.New("invalid environment declaration name")
		}
		if variable.Scope != "all" && variable.Scope != "preview" && variable.Scope != "production" {
			return nil, errors.New("invalid Cloud environment declaration scope")
		}
		if variable.Scope == "preview" || reservedEnvironment(variable.Name) {
			continue
		}
		old, exists := picked[variable.Name]
		if exists && old.scope == variable.Scope {
			return nil, errors.New("duplicate Cloud environment declaration")
		}
		if !exists || variable.Scope == "production" {
			picked[variable.Name] = struct {
				scope  string
				secret bool
			}{variable.Scope, variable.Secret}
		}
	}
	for key, declaration := range picked {
		var value *string
		if old, ok := values["runtime/"+key]; ok {
			value = old.Value
		} else if old, ok = values["build/"+key]; ok {
			value = old.Value
		}
		delete(values, "build/"+key)
		delete(values, "runtime/"+key)
		scope := "both"
		if declaration.secret {
			scope = "runtime"
			value = nil
		}
		values[scope+"/"+key] = EnvironmentVariable{Key: key, Value: value, Scope: scope, Secret: declaration.secret}
	}
	for _, variable := range values {
		c.Environment = append(c.Environment, variable)
	}
	return normalizeConfiguration(c, nil)
}

// Deployment defaults surface only newly declared names. Explicit removals are
// retained in encrypted settings so uploading a package cannot restore them.
func mergeDeclaredEnvironment(configuration, declared *DeploymentConfiguration) {
	known := map[string]bool{}
	for _, variable := range configuration.Environment {
		known[variable.Key] = true
	}
	for _, key := range configuration.RemovedEnvironment {
		known[key] = true
	}
	for _, variable := range declared.Environment {
		if !known[variable.Key] {
			configuration.Environment = append(configuration.Environment, variable)
		}
	}
}
