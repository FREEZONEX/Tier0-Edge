package appinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"sort"
	"strings"

	"backend/internal/domain/common"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
)

type BundleRole struct {
	Key         string `json:"role_key"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}
type RolePlanItem struct {
	BundleRole
	ExistingName        string `json:"existingName,omitempty"`
	ExistingDescription string `json:"existingDescription,omitempty"`
	Revision            int64  `json:"revision,omitempty"`
}
type RolePlan struct {
	Items  []RolePlanItem `json:"items"`
	Digest string         `json:"digest"`
}

func readBundleRoles(raw []byte) ([]BundleRole, error) {
	return parseBundleRoles(raw, true)
}

var roleLocale = regexp.MustCompile(`^[a-z]{2}(-[A-Z]{2})?$`)

// The workspace stores one label per role. Prefer the export's default locale, then
// legacy text and a deterministic fallback for historical multilingual roles.
func roleText(raw json.RawMessage, labels map[string]string, locale string) (string, error) {
	var plain string
	if len(raw) != 0 && json.Unmarshal(raw, &plain) != nil {
		var legacy map[string]string
		if json.Unmarshal(raw, &legacy) != nil {
			return "", errors.New("Invalid role text")
		}
		maps.Copy(legacy, labels)
		labels = legacy
	}
	fallback := ""
	for tag, value := range labels {
		if !roleLocale.MatchString(tag) {
			return "", errors.New("Invalid role locale")
		}
		if strings.TrimSpace(value) != "" && (fallback == "" || tag < fallback) {
			fallback = tag
		}
	}
	for _, value := range []string{labels[locale], plain, labels["en"], labels["en-US"], labels["zh"], labels["zh-CN"], labels[fallback]} {
		if text := strings.TrimSpace(value); text != "" {
			return text, nil
		}
	}
	return "", nil
}

func parseBundleRoles(raw []byte, strict bool) ([]BundleRole, error) {
	var file struct {
		Roles []struct {
			Key          string            `json:"role_key"`
			Alias        string            `json:"key"`
			Name         json.RawMessage   `json:"name"`
			Description  json.RawMessage   `json:"description"`
			Locale       string            `json:"default_locale"`
			Names        map[string]string `json:"role_name_i18n"`
			Descriptions map[string]string `json:"role_description_i18n"`
		} `json:"roles"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if strict {
		// In particular, never silently accept user or group assignments.
		decoder.DisallowUnknownFields()
	}
	if !json.Valid(raw) || decoder.Decode(&file) != nil || file.Roles == nil || len(file.Roles) > 200 {
		return nil, errors.New("Invalid roles.json")
	}
	result := make([]BundleRole, 0, len(file.Roles))
	seen := map[string]bool{}
	for _, r := range file.Roles {
		if r.Key == "" {
			r.Key = r.Alias
		}
		if strict && r.Alias != "" && r.Key != r.Alias || r.Locale != "" && !roleLocale.MatchString(r.Locale) {
			return nil, errors.New("Invalid role key or default locale in roles.json")
		}
		name, nameErr := roleText(r.Name, r.Names, r.Locale)
		description, descErr := roleText(r.Description, r.Descriptions, r.Locale)
		if nameErr != nil || descErr != nil || !businessKey.MatchString(r.Key) || common.ExceedNameLimit(r.Key) ||
			seen[r.Key] || name == "" || common.ExceedNameLimit(name) || common.ExceedDescLimit(description) {
			return nil, errors.New("Invalid or duplicate role in roles.json")
		}
		seen[r.Key] = true
		result = append(result, BundleRole{r.Key, name, description})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Key < result[j].Key })
	return result, nil
}
func previewRolePlan(ctx context.Context, roles []BundleRole) (*RolePlan, error) {
	if len(roles) == 0 {
		return nil, nil
	}
	keys := make([]string, len(roles))
	for i, r := range roles {
		keys[i] = r.Key
	}
	var existing []repo.BusinessRole
	if err := repo.GetUnsConn(ctx).Select("role_key,name,description,revision").Where("role_key IN ?", keys).Find(&existing).Error; err != nil {
		return nil, err
	}
	registry := map[string]repo.BusinessRole{}
	for _, r := range existing {
		registry[r.Key] = r
	}
	plan := &RolePlan{Items: make([]RolePlanItem, 0, len(roles))}
	for _, r := range roles {
		current := registry[r.Key]
		plan.Items = append(plan.Items, RolePlanItem{r, current.Name, current.Description, current.Revision})
	}
	digest, err := resourceDigest(plan.Items)
	plan.Digest = digest
	return plan, err
}
func importRolePlan(ctx context.Context, roles []BundleRole, request InstallRequest) ([]unsv2.Role, error) {
	if len(roles) == 0 {
		return nil, nil
	}
	db := repo.GetUnsConn(ctx)
	if err := repo.LockBusinessRoles(db); err != nil {
		return nil, err
	}
	if request.MCP != nil {
		run := mcpRunFrom(ctx)
		if run == nil || run.appID != request.AppID || *request.MCP != run.mcpConfirmation ||
			run.rolePlanDigest == "" || request.RolePlanDigest != run.rolePlanDigest || request.SkipInvalidRoles || len(request.RenameRoleKeys) != 0 {
			return nil, forbiddenRequest("Invalid App role confirmation")
		}
		if err := run.refresh(ctx); err != nil {
			return nil, err
		}
	}
	plan, err := previewRolePlan(ctx, roles)
	if err != nil {
		return nil, err
	}
	if plan.Digest != request.RolePlanDigest {
		return nil, &requestError{409, "Role plan changed. Preview the package again."}
	}
	rename := map[string]bool{}
	for _, k := range request.RenameRoleKeys {
		rename[k] = true
	}
	result := make([]unsv2.Role, 0, len(roles))
	for _, r := range plan.Items {
		name := r.Name
		if r.Revision == 0 {
			if err = db.Exec("INSERT INTO workspace_business_role(role_key,name,description) VALUES (?,?,?)", r.Key, r.Name, r.Description).Error; err != nil {
				return nil, err
			}
		} else if request.MCP != nil {
			// The workspace owns shared labels, descriptions and assignments.
			name = r.ExistingName
		} else {
			name = r.ExistingName
			if rename[r.Key] && r.ExistingName != r.Name {
				name = r.Name
				delete(rename, r.Key)
			}
			description := r.ExistingDescription
			if r.Description != "" && !strings.Contains("\n"+description+"\n", "\n"+r.Description+"\n") {
				description = strings.TrimSpace(description + "\n" + r.Description)
			}
			if name != r.ExistingName || description != r.ExistingDescription {
				if err = db.Exec("UPDATE workspace_business_role SET name=?,description=?,revision=revision+1 WHERE role_key=?", name, description, r.Key).Error; err != nil {
					return nil, err
				}
			}
		}
		result = append(result, unsv2.Role{ID: r.Key, Name: name})
	}
	if len(rename) > 0 {
		return nil, invalidRequest("Unknown role rename choice")
	}
	return result, nil
}
