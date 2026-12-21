package sourcestream

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/license"
	"backend/internal/mcpaccess"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/google/uuid"
)

// CenterEdgeSource is an internal reference, never a device connection.
const CenterEdgeSource Protocol = "edge"

type persistCenterReferencesKey struct{}
type previewCenterReferencesKey struct{}

func CenterSourceTargetProtocol(protocol string) bool {
	switch Protocol(protocol) {
	case MQTT, OPCUA, ModbusTCP, USBHID, HTTP, OAuth, EdgeSQL, FileRead, OpenProtocol:
		return true
	}
	return false
}

func (s *Service) SetCenterSourceTransport(call func(context.Context, string, string, any) (json.RawMessage, error)) {
	s.centerSourceCall = call
}

func (t ProgramSourceTarget) valid() bool {
	id, err := strconv.ParseInt(t.SourceID, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == t.SourceID && t.ConfigRevision > 0 && len(t.FleetNodeID) > 0 && len(t.FleetNodeID) <= 128 && !strings.ContainsAny(t.FleetNodeID, "/\\%?#\r\n\x00") && t.FleetNodeID != "local"
}

func (b ProgramSourceBinding) executionSourceID() string {
	if b.Target == nil {
		return b.SourceID
	}
	refs := append([]string{}, b.Resources...)
	slices.Sort(refs)
	raw, _ := json.Marshal(struct {
		Target    *ProgramSourceTarget
		Resources []string
	}{b.Target, refs})
	digest := sha256.Sum256(append([]byte("enterprise-center-source/v1\x00"), raw...))
	// Stable, positive and exactly representable by the JavaScript SDK. A hash
	// collision is rejected by comparing the complete stored target below.
	return strconv.FormatUint((binary.BigEndian.Uint64(digest[:8])&((1<<52)-1))|(1<<52), 10)
}

func centerSourceTarget(def SourceDefinition) (ProgramSourceTarget, error) {
	var target ProgramSourceTarget
	if def.Protocol != CenterEdgeSource || json.Unmarshal(def.Extensions["edgeTarget"], &target) != nil || !target.valid() {
		return target, repo.ErrInvalidArgument
	}
	return target, nil
}

func validateCenterSource(def SourceDefinition) error {
	target, err := centerSourceTarget(def)
	if err != nil || def.Endpoint != "edge://"+target.FleetNodeID+"/"+target.SourceID || def.CredentialRef != "" || def.RuntimeLocation != "local" || def.ConnectionRole() != ClientRole || len(def.Extensions) != 1 {
		return repo.ErrInvalidArgument
	}
	// No connection settings or private material can be smuggled into a reference.
	if def.HTTP != nil || def.MQTT != nil || def.OPCUA != nil || def.Modbus != nil || def.SQL != nil || def.File != nil || def.OpenProtocol != nil || def.Kafka != nil || def.S7 != nil || def.KNX != nil || def.BACnet != nil || def.SNMP != nil || len(def.Industrial) != 0 || def.SourceType != "" {
		return repo.ErrInvalidArgument
	}
	return validateName(def.Name, def.Description)
}

func (s *Service) centerSourceContext(ctx context.Context, version repo.StreamVersion) (context.Context, error) {
	if !license.Default().IsHost() || s.centerSourceCall == nil {
		return ctx, ErrUnavailable
	}
	subject, ok := contextx.SubjectFrom(ctx)
	if version.ID != 0 {
		plan, err := version.ProgramExecutionPlan()
		if err != nil || s.programAuthority == nil {
			return ctx, ErrForbidden
		}
		subject, err = s.programAuthority(ctx, plan.Authority)
		if err != nil {
			return ctx, err
		}
		ok = true
	}
	if !ok || !contextx.HasIdentity(subject) || subject.FleetTask != nil || subject.APIKeyAppID != "" || !contextx.HasResource(subject, "cluster.edge.manage") || !contextx.HasResource(subject, "uns.source") || !contextx.HasResource(subject, "uns.read") || !contextx.HasResource(subject, "uns.stream.manage") {
		return ctx, ErrForbidden
	}
	if subject.MCPRestricted && (!mcpaccess.Has(subject, "fleet.manage") || !mcpaccess.Has(subject, "uns.source") || !mcpaccess.Has(subject, "uns.read") || !mcpaccess.Has(subject, "uns.stream.manage")) {
		return ctx, ErrForbidden
	}
	return contextx.WithSubject(ctx, subject), nil
}

type centerSourceCatalog struct {
	ID             string         `json:"id"`
	ConfigRevision int64          `json:"configRevision"`
	Protocol       string         `json:"protocol"`
	Resources      []edgeResource `json:"resources"`
}

func (s *Service) compileCenterSource(ctx context.Context, binding ProgramSourceBinding, dependency streamexec.ProgramSource, manifest streamexec.ProgramManifest) (repo.StreamSourceSnapshot, error) {
	out := repo.StreamSourceSnapshot{Alias: dependency.Key(), ConfigRevision: 1, Resources: append([]string{}, dependency.Resources...)}
	out.SourceID, _ = strconv.ParseInt(dependency.ID, 10, 64)
	checked, err := s.centerSourceContext(ctx, repo.StreamVersion{})
	if err != nil {
		return out, err
	}
	raw, err := s.centerSourceCall(checked, binding.Target.FleetNodeID, "sourceResourceCatalog", map[string]any{"id": binding.Target.SourceID, "configRevision": binding.Target.ConfigRevision})
	if err != nil {
		return out, err
	}
	var catalog centerSourceCatalog
	if json.Unmarshal(raw, &catalog) != nil || catalog.ID != binding.Target.SourceID || catalog.ConfigRevision != binding.Target.ConfigRevision {
		return out, repo.ErrConflict
	}
	native := []NativeResource{}
	for _, ref := range dependency.Resources {
		var selected *edgeResource
		for i := range catalog.Resources {
			if catalog.Resources[i].ResourceRef == ref {
				if selected != nil {
					return out, repo.ErrInvalidArgument
				}
				selected = &catalog.Resources[i]
			}
		}
		if selected == nil || selected.ConfigRevision != binding.Target.ConfigRevision {
			return out, invalid("sources.resources", "undeclared")
		}
		models := []AccessModel{}
		if slices.Contains(selected.Modes, "read") {
			models = append(models, RequestReply)
		}
		if slices.Contains(selected.Modes, "receive") {
			models = append(models, Publish)
		}
		for _, entry := range manifest.Entries {
			if entry.SourceKey() == dependency.Key() && entry.Kind == "source-event" && catalog.Protocol != string(MQTT) && catalog.Protocol != string(OPCUA) && catalog.Protocol != string(ModbusTCP) && catalog.Protocol != string(USBHID) {
				return out, invalid("sources.resources", "unsupportedSubscriptionProtocol")
			}
			if entry.SourceKey() == dependency.Key() && entry.Kind == "source-event" && slices.Contains(entry.ResourceRefs, ref) && !slices.Contains(models, Publish) {
				return out, invalid("sources.resources", "publishUnsupported")
			}
		}
		if len(models) == 0 {
			return out, invalid("sources.resources", "unsupportedCapability")
		}
		schema, _ := json.Marshal(selected.OutputSchema)
		metadata := selected.Metadata
		if metadata == nil {
			metadata = map[string]any{}
		}
		metadata["edgeProtocol"] = catalog.Protocol
		native = append(native, NativeResource{ID: ref, Name: selected.Name, Models: models, Schema: schema, Metadata: metadata})
	}
	// Polling uses only the existing Edge acquisition contract. Connection,
	// query text and arbitrary transport fields remain exclusively on the Edge.
	var request EdgeSubscriptionRequest
	if err = applyCenterAcquisition(&request, binding.Acquisition); err != nil {
		return out, err
	}
	targetRaw, _ := json.Marshal(binding.Target)
	def := SourceDefinition{Name: "Edge " + binding.Target.SourceID, Protocol: CenterEdgeSource, Endpoint: "edge://" + binding.Target.FleetNodeID + "/" + binding.Target.SourceID, RuntimeLocation: "local", Extensions: map[string]json.RawMessage{"edgeTarget": targetRaw}}
	document, _ := json.Marshal(def)
	slices.SortFunc(native, func(a, b NativeResource) int { return strings.Compare(a.ID, b.ID) })
	resources, _ := json.Marshal(native)
	if persist, _ := ctx.Value(persistCenterReferencesKey{}).(bool); !persist {
		if previews, _ := ctx.Value(previewCenterReferencesKey{}).(map[int64]repo.Source); previews != nil {
			previews[out.SourceID] = repo.Source{ID: out.SourceID, Name: def.Name, Protocol: string(CenterEdgeSource), Document: string(document), Resources: string(resources), ConfigRevision: 1, Revision: 1, DesiredState: "enabled", Health: "healthy"}
		}
		return out, nil
	}
	r := repo.NewSourceStreamRepo(ctx)
	row, err := r.Source(ctx, out.SourceID)
	if repo.IsSourceStreamMissing(err) {
		row, err = r.CreateSource(ctx, repo.Source{ID: out.SourceID, Name: def.Name, Protocol: string(CenterEdgeSource), Document: string(document)})
		if err != nil {
			row, err = r.Source(ctx, out.SourceID)
		}
	}
	if err != nil {
		return out, err
	}
	// JSONB changes object key order and whitespace on round trips. Compare
	// values while preserving numeric precision, never serialized bytes.
	if row.Protocol != string(CenterEdgeSource) || !durableJSONEqual([]byte(row.Document), document) || row.DesiredState == "disabled" {
		return out, repo.ErrConflict
	}
	// Freeze resource identities in the document's Source row. A later Stream
	// cannot silently replace an existing release's resource contracts.
	if !durableJSONEqual([]byte(row.Resources), []byte("[]")) && !durableJSONEqual([]byte(row.Resources), resources) {
		return out, repo.ErrConflict
	}
	resourceJSON := string(resources)
	err = r.ObserveSource(ctx, row.ID, row.Revision, "healthy", "", &resourceJSON)
	return out, err
}

func applyCenterAcquisition(request *EdgeSubscriptionRequest, acquisition map[string]json.RawMessage) error {
	for field, raw := range acquisition {
		var err error
		switch field {
		case "qos":
			err = json.Unmarshal(raw, &request.QoS)
		case "pollIntervalMs":
			err = json.Unmarshal(raw, &request.PollIntervalMs)
		case "samplingIntervalMs":
			err = json.Unmarshal(raw, &request.SamplingIntervalMs)
		case "ranges":
			err = json.Unmarshal(raw, &request.Ranges)
		case "resourceRefs", "topicFilters", "nodeIds": // The manifest pins the resource selection.
			return invalid("acquisition."+field, "useResources")
		default:
			return invalid("acquisition."+field, "unsupportedCapability")
		}
		if err != nil {
			return repo.ErrInvalidArgument
		}
	}
	if request.QoS < 0 || request.QoS > 2 || request.PollIntervalMs < 0 || request.SamplingIntervalMs < 0 {
		return repo.ErrInvalidArgument
	}
	return nil
}

func (s *Service) readCenterSource(ctx context.Context, version repo.StreamVersion, def SourceDefinition, call streamexec.ProgramCall) (json.RawMessage, error) {
	if call.Kind != "source.read" || len(call.Input) != 0 {
		return nil, streamexec.ErrSourceDenied
	}
	target, err := centerSourceTarget(def)
	if err != nil {
		return nil, err
	}
	checked, err := s.centerSourceContext(ctx, version)
	if err != nil {
		return nil, err
	}
	var params EdgeResourceReadParams
	if len(call.Options) > 0 {
		decoder := json.NewDecoder(strings.NewReader(string(call.Options)))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&params) != nil {
			return nil, repo.ErrInvalidArgument
		}
	}
	raw, err := s.centerSourceCall(checked, target.FleetNodeID, "sourceResourceRead", map[string]any{"id": target.SourceID, "configRevision": target.ConfigRevision, "resourceRef": call.ResourceRef, "params": params, "timeoutMs": 5000})
	if err != nil {
		return nil, err
	}
	if !json.Valid(raw) || len(raw) > streamexec.MaxJSONBytes {
		return nil, streamexec.ErrOutput
	}
	return raw, nil
}

func (s *Service) watchCenterSource(ctx context.Context, row repo.Source, plans []ExecutionPlan, emit func(SourceInput) error) error {
	var def SourceDefinition
	if json.Unmarshal([]byte(row.Document), &def) != nil || validateCenterSource(def) != nil {
		return repo.ErrInvalidArgument
	}
	target, err := centerSourceTarget(def)
	if err != nil {
		return err
	}
	if len(plans) == 0 {
		return repo.ErrInvalidArgument
	}
	request := EdgeSubscriptionRequest{Action: "exchange", ID: target.SourceID, ConfigRevision: target.ConfigRevision}
	query := plans[0].ProgramWatchQuery()
	request.Resources = query.ResourceRefs
	request.QoS = query.QoS
	if err = applyCenterAcquisition(&request, plans[0].programSourceBinding().Acquisition); err != nil {
		return err
	}
	// Use the selected revision's redacted descriptors to fill native ranges;
	// never forward connection parameters from the center.
	var resources []NativeResource
	if row.DecodeProgramResources(&resources) != nil {
		return repo.ErrInvalidArgument
	}
	for _, resource := range resources {
		if !slices.Contains(request.Resources, resource.ID) {
			continue
		}
		protocol, _ := resource.Metadata["edgeProtocol"].(string)
		if protocol == string(OPCUA) && request.SamplingIntervalMs == 0 {
			request.SamplingIntervalMs = 1000
		}
		if protocol == string(ModbusTCP) && len(request.Ranges) == 0 {
			for _, selected := range resources {
				if !slices.Contains(request.Resources, selected.ID) {
					continue
				}
				raw, _ := json.Marshal(selected.Metadata)
				var native struct {
					Table    string `json:"table"`
					Address  *int   `json:"address"`
					Quantity int    `json:"quantity"`
				}
				if json.Unmarshal(raw, &native) != nil || native.Address == nil {
					return repo.ErrInvalidArgument
				}
				request.Ranges = append(request.Ranges, EdgeSubscriptionRange{ID: strings.TrimPrefix(selected.ID, "modbus:"), Table: native.Table, Address: native.Address, Quantity: native.Quantity})
			}
		}
	}
	identities := []string{}
	for _, plan := range plans {
		identities = append(identities, fmt.Sprintf("%d/%d/%s", plan.StreamID, plan.VersionID, plan.EntryID))
	}
	slices.Sort(identities)
	identity, _ := json.Marshal(struct {
		Source int64
		Plans  []string
		Query  WatchQuery
	}{row.ID, identities, query})
	request.SubscriptionID = uuid.NewSHA1(uuid.NameSpaceOID, identity).String()
	var lastChecked context.Context
	authorize := func() (context.Context, error) {
		checked := ctx
		for _, plan := range plans {
			version, e := repo.NewSourceStreamRepo(ctx).Version(ctx, plan.StreamID, plan.VersionID)
			if e != nil {
				return ctx, e
			}
			checked, e = s.centerSourceContext(ctx, version)
			if e != nil {
				return ctx, e
			}
		}
		return checked, nil
	}
	defer func() {
		if ctx.Err() == nil || lastChecked == nil {
			return
		}
		bounded, cancel := context.WithTimeout(context.WithoutCancel(lastChecked), 3*time.Second)
		defer cancel()
		request.Action = "cancel"
		_, _ = s.centerSourceCall(bounded, target.FleetNodeID, "sourceSubscriptionExchange", request)
	}()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		checked, e := authorize()
		if e != nil {
			return e
		}
		lastChecked = checked
		bounded, cancel := context.WithTimeout(checked, 5*time.Second)
		raw, e := s.centerSourceCall(bounded, target.FleetNodeID, "sourceSubscriptionExchange", request)
		cancel()
		if e != nil {
			return e
		}
		var batch EdgeSubscriptionBatch
		if len(raw) > edgeSubscriptionMaxBytes || json.Unmarshal(raw, &batch) != nil || batch.SubscriptionID != request.SubscriptionID || batch.ConfigRevision != request.ConfigRevision || batch.Epoch == "" || len(batch.Events) > 64 {
			return repo.ErrInvalidArgument
		}
		if request.Epoch != batch.Epoch {
			request.Epoch = batch.Epoch
			request.AckSequence = 0
		}
		ReportWatchReady(ctx, batch.AcquisitionState == "running")
		for _, event := range batch.Events {
			if event.SourceID != target.SourceID || event.SubscriptionID != request.SubscriptionID || event.ConfigRevision != target.ConfigRevision || event.Epoch != request.Epoch || event.Sequence <= request.AckSequence || event.CollectedAt <= 0 || len(event.Data) > 256*1024 || !json.Valid(event.Data) {
				return repo.ErrInvalidArgument
			}
			matched := slices.Contains(request.Resources, event.ResourceRef)
			if strings.HasPrefix(event.ResourceRef, "mqtt:") {
				for _, ref := range request.Resources {
					matched = matched || mqttFilterMatches(strings.TrimPrefix(ref, "mqtt:"), strings.TrimPrefix(event.ResourceRef, "mqtt:"))
				}
			}
			if !matched {
				return repo.ErrInvalidArgument
			}
			var data any
			decoder := json.NewDecoder(strings.NewReader(string(event.Data)))
			decoder.UseNumber()
			if decoder.Decode(&data) != nil {
				return repo.ErrInvalidArgument
			}
			deliveryID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(request.SubscriptionID+"/"+event.Epoch+"/"+strconv.FormatInt(event.Sequence, 10))).String()
			if e = emit(SourceInput{DeliveryID: deliveryID, ResourceRef: event.ResourceRef, Data: data, ReceivedAt: event.CollectedAt}); e != nil {
				return e
			}
			request.AckSequence = event.Sequence
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (p ExecutionPlan) IsCenterSource() bool {
	return p.programSourceBinding().Target != nil
}
