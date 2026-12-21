package mcpserver

import (
	"context"
	"errors"
	"strconv"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	"backend/internal/domain/mqtt"
	"backend/internal/domain/unsv2"
	"backend/internal/mcpaccess"
	"backend/internal/repo"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mqttTools struct {
	service *mqtt.Service
	audit   *audit.Service
	refresh func(context.Context, contextx.Subject) (contextx.Subject, error)
}

func (s *Service) SetMQTT(service *mqtt.Service, log *audit.Service, refresh func(context.Context, contextx.Subject) (contextx.Subject, error)) {
	if service != nil && refresh != nil {
		s.mqtt = &mqttTools{service: service, audit: log, refresh: refresh}
	}
}

type mqttDeviceList struct {
	Keyword string `json:"keyword,omitempty"`
	Offset  int    `json:"offset,omitempty"`
}
type mqttDeviceCreate struct {
	Name                        string `json:"name"`
	Description                 string `json:"description,omitempty"`
	ClientIDRandomSuffixEnabled bool   `json:"clientIdRandomSuffixEnabled,omitempty" jsonschema:"Allow simultaneous connections with distinct Client ID suffixes"`
}
type mqttDeviceTarget struct {
	DeviceID string `json:"deviceId" jsonschema:"Exact string ID from list_mqtt_devices"`
}
type mqttDeviceState struct {
	DeviceID string `json:"deviceId"`
	Enabled  *bool  `json:"enabled"`
}

// Only expose device credentials on issuance. Never return a raw client record,
// its historic connectivity flag, or a numeric ID that might be rounded.
func mqttDeviceView(row map[string]any, issue bool) map[string]any {
	out := map[string]any{
		"deviceId": strconv.FormatInt(row["id"].(int64), 10),
		"name":     row["name"], "description": row["description"],
		"clientId": row["clientId"], "username": row["username"],
		"enabled":                     row["authStatus"] == repo.AuthStatusActive,
		"clientIdRandomSuffixEnabled": row["clientIdRandomSuffixEnabled"],
	}
	if issue {
		out["password"] = row["password"]
	}
	if revoked, ok := row["sessionsRevoked"].(bool); ok {
		out["sessionsRevoked"] = revoked
	}
	return out
}

func safeMQTTError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, mqtt.ErrInvalid):
		return &unsv2.Fault{Code: "INVALID_MQTT_DEVICE", Message: "Check the device ID, name, description and required fields."}
	case errors.Is(err, mqtt.ErrNotFound):
		return &unsv2.Fault{Code: "MQTT_DEVICE_NOT_FOUND", Message: "Select an existing device from list_mqtt_devices."}
	default:
		return &unsv2.Fault{Code: "MQTT_OPERATION_FAILED", Message: "Check Edge MQTT settings and list devices before retrying."}
	}
}

func mqttTool[I any](m *mqttTools, server *mcp.Server, subject contextx.Subject, tool *mcp.Tool, run func(context.Context, I) (map[string]any, error)) {
	deleting := tool.Name == "delete_mqtt_device"
	if deleting && !contextx.HasResource(subject, "mqtt.auth.delete") {
		return
	}
	mcp.AddTool(server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in I) (*mcp.CallToolResult, any, error) {
		actor, err := m.refresh(ctx, subject)
		if err != nil || actor.UserID != subject.UserID || actor.MCPGrantID != subject.MCPGrantID ||
			!mcpaccess.CanManageMQTT(actor) || (deleting && !contextx.HasResource(actor, "mqtt.auth.delete")) {
			return finish(nil, &unsv2.Fault{Code: "FORBIDDEN", Message: "Check MQTT device management consent and current account permissions."})
		}
		ctx = contextx.WithSubject(ctx, actor)
		out, err := run(ctx, in)
		if m.audit != nil {
			record := audit.RecordInput{ResType: audit.ResTypeMQTTAuth, BusinessType: tool.Name, Detail: map[string]any{"tool": tool.Name}}
			record.ResID, _ = out["deviceId"].(string)
			if err != nil {
				record.Result = "failed"
			}
			if revoked, ok := out["sessionsRevoked"].(bool); ok {
				record.Detail["sessionsRevoked"] = revoked
			}
			m.audit.Record(ctx, record)
		}
		return finish(out, safeMQTTError(err))
	})
}

func (m *mqttTools) deviceID(ctx context.Context, raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != raw {
		return 0, mqtt.ErrInvalid
	}
	return id, m.service.RequireDevice(ctx, id)
}

func (m *mqttTools) register(server *mcp.Server, actor contextx.Subject) {
	mqttTool(m, server, actor, readOnlyTool("list_mqtt_devices", "List ordinary MQTT device accounts without passwords. Filter by keyword or continue with nextOffset. Enabled indicates sign-in permission, not an online session."), func(ctx context.Context, in mqttDeviceList) (map[string]any, error) {
		if in.Offset < 0 {
			return nil, mqtt.ErrInvalid
		}
		page, err := m.service.ListClients(ctx, "device", in.Keyword)
		if err != nil {
			return nil, err
		}
		rows := page["list"].([]map[string]any)
		start := min(in.Offset, len(rows))
		end := min(start+50, len(rows))
		items := make([]map[string]any, 0, end-start)
		for _, row := range rows[start:end] {
			items = append(items, mqttDeviceView(row, false))
		}
		out := map[string]any{"devices": items, "total": len(rows)}
		if end < len(rows) {
			out["nextOffset"] = end
		}
		return out, nil
	})
	create := operationTool("create_mqtt_device", "Create an ordinary MQTT device account. Store the generated password securely now. Never print or log it. Do not retry blindly.", false)
	create.Annotations.IdempotentHint = false
	mqttTool(m, server, actor, create, func(ctx context.Context, in mqttDeviceCreate) (map[string]any, error) {
		row, err := m.service.GenerateClient(ctx, mqtt.ClientCommand{Name: in.Name, Description: in.Description, UserID: actor.UserID, ClientIDRandomSuffixEnabled: in.ClientIDRandomSuffixEnabled})
		if err != nil {
			return nil, err
		}
		return mqttDeviceView(row, true), nil
	})
	reset := operationTool("reset_mqtt_device_password", "Rotate the password and disconnect this device. Store the new password securely now. Never print or log it. If sessionsRevoked is false, check active sessions in Edge.", true)
	reset.Annotations.IdempotentHint = false
	mqttTool(m, server, actor, reset, func(ctx context.Context, in mqttDeviceTarget) (map[string]any, error) {
		id, err := m.deviceID(ctx, in.DeviceID)
		if err != nil {
			return nil, err
		}
		row, err := m.service.ResetPassword(ctx, id, actor.UserID)
		if err != nil {
			return nil, err
		}
		return mqttDeviceView(row, true), nil
	})
	mqttTool(m, server, actor, operationTool("set_mqtt_device_enabled", "Enable or disable a device account. Disabling disconnects its clients. If sessionsRevoked is false, check active sessions in Edge.", true), func(ctx context.Context, in mqttDeviceState) (map[string]any, error) {
		if in.Enabled == nil {
			return nil, mqtt.ErrInvalid
		}
		id, err := m.deviceID(ctx, in.DeviceID)
		if err != nil {
			return nil, err
		}
		row, err := m.service.SetAuth(ctx, id, actor.UserID, *in.Enabled)
		if err != nil {
			return nil, err
		}
		return mqttDeviceView(row, false), nil
	})
	mqttTool(m, server, actor, operationTool("delete_mqtt_device", "Delete a device account and disconnect its clients. If sessionsRevoked is false, check active sessions in Edge.", true), func(ctx context.Context, in mqttDeviceTarget) (map[string]any, error) {
		id, err := m.deviceID(ctx, in.DeviceID)
		if err != nil {
			return nil, err
		}
		out, err := m.service.DeleteClient(ctx, id, actor.UserID)
		if err != nil {
			return nil, err
		}
		delete(out, "id")
		out["deviceId"] = in.DeviceID
		return out, nil
	})
}
