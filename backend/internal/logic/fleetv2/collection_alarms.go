package fleetv2

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"backend/internal/contextx"
	"backend/internal/domain/cluster"
	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/collectionalarmcenter"
	"backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/svc"
)

type alarmRuleScope struct {
	StreamID json.RawMessage `json:"streamId,omitempty"`
	SourceID json.RawMessage `json:"sourceId,omitempty"`
}

type alarmReadRequest struct {
	alarmRuleScope
	Points *alarmPointQuery `json:"points,omitempty"`
}

func (r alarmReadRequest) authorize(ctx context.Context, subject contextx.Subject, node string, owner alarmOwner) error {
	if !owner.canRead(subject) || r.Points != nil && (owner.streamID == 0 || !permission.AllowsResource(subject, "uns.read")) {
		return cluster.ErrUnauthorized
	}
	return checkAlarmStreamAccess(ctx, subject.UserID, node, owner.streamID)
}

func checkAlarmStreamAccess(ctx context.Context, userID int64, node string, streamID int64) error {
	if streamID == 0 {
		return nil
	}
	allowed, err := repo.StreamAccessAllowed(ctx, userID, node, streamID)
	if err != nil {
		return err
	}
	if !allowed {
		return cluster.ErrUnauthorized
	}
	return nil
}

type alarmOwner struct {
	streamID int64
	sourceID int64
}

func (r *alarmRuleRequest) prepare(ctx context.Context, node string) error {
	selection := r.Rule.Recipients
	r.Rule.Recipients = nil
	if r.AudienceKey != nil || r.Rule.LocalAudience != "" || r.Rule.FleetAudience != "" || r.ExpectedRevision == nil || *r.ExpectedRevision < 0 || r.Rule.ValidateDraft() != nil {
		return ErrInvalid
	}
	key, err := collectionalarmcenter.PrepareAudience(ctx, node, r.Rule, selection)
	r.AudienceKey = key
	return err
}

func exposeRuleAudiences(ctx context.Context, node string, rules []collectionalarm.Rule, subject contextx.Subject) error {
	for i := range rules {
		if !alarmRuleAccess(subject, rules[i].Kind) {
			rules[i].LocalAudience, rules[i].FleetAudience = "", ""
		}
	}
	return collectionalarmcenter.LoadAudiences(ctx, node, rules)
}

func publicRule(ctx context.Context, node string, result collectionalarm.Rule, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	rules := []collectionalarm.Rule{result}
	if err := collectionalarmcenter.LoadAudiences(ctx, node, rules); err != nil {
		return nil, err
	}
	return rules[0], nil
}

type alarmRuleRequest struct {
	AudienceKey *string `json:"audienceKey,omitempty"`
	fleet       bool
	alarmRuleScope
	ExpectedRevision *int64               `json:"expectedRevision"`
	Rule             collectionalarm.Rule `json:"rule"`
}

func (scope alarmRuleScope) owner(required bool) (alarmOwner, error) {
	if scope.StreamID != nil && scope.SourceID != nil {
		return alarmOwner{}, ErrInvalid
	}
	id := scope.StreamID
	if id == nil {
		id = scope.SourceID
	}
	if id == nil && !required {
		return alarmOwner{}, nil
	}
	if id == nil {
		return alarmOwner{}, ErrInvalid
	}
	var text string
	if json.Unmarshal(id, &text) != nil {
		return alarmOwner{}, ErrInvalid
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil || value <= 0 || strconv.FormatInt(value, 10) != text {
		return alarmOwner{}, ErrInvalid
	}
	if scope.StreamID != nil {
		return alarmOwner{streamID: value}, nil
	}
	return alarmOwner{sourceID: value}, nil
}

func (owner alarmOwner) resourceID() string {
	if owner.streamID != 0 {
		return "stream:" + strconv.FormatInt(owner.streamID, 10)
	}
	if owner.sourceID != 0 {
		return "source:" + strconv.FormatInt(owner.sourceID, 10)
	}
	return "node"
}

func (owner alarmOwner) matches(rule collectionalarm.Rule) bool {
	streamID, sourceID := rule.Owner()
	switch {
	case owner.streamID != 0:
		return owner.streamID == streamID
	case owner.sourceID != 0:
		return owner.sourceID == sourceID && rule.Kind == collectionalarm.KindSourceWatch
	default:
		return true
	}
}

func (owner alarmOwner) canRead(subject contextx.Subject) bool {
	switch {
	case owner.streamID != 0:
		return permission.AllowsResource(subject, "uns.stream")
	case owner.sourceID != 0:
		return permission.AllowsResource(subject, "uns.source")
	default:
		return true
	}
}

func (owner alarmOwner) validate(ctx context.Context) error {
	switch {
	case owner.streamID != 0:
		_, err := repo.NewSourceStreamRepo(ctx).Stream(ctx, owner.streamID)
		return err
	case owner.sourceID != 0:
		_, err := repo.NewSourceStreamRepo(ctx).Source(ctx, owner.sourceID)
		return err
	}
	return nil
}

func alarmSession(ctx context.Context) (contextx.Subject, bool) {
	subject, ok := contextx.SubjectFrom(ctx)
	return subject, ok && subject.AuthType == "session" && subject.UserID > 0 &&
		subject.APIKeyID == 0 && subject.FleetTask == nil && !subject.MCPRestricted
}

func dispatchAlarm(ctx context.Context, services *svc.ServiceContext, op string, raw []byte) (any, error) {
	app := services.App
	subject, ok := alarmSession(ctx)
	if !ok {
		return nil, cluster.ErrUnauthorized
	}
	if len(raw) > 64*1024 {
		return nil, ErrInvalid
	}
	if op == "alarmsLocalRecordsList" || op == "alarmsLocalRecordsAck" {
		if app.AlarmCenter == nil {
			return nil, collectionalarmcenter.ErrUnavailable
		}
		if !permission.AllowsResource(subject, "uns.stream") || !permission.AllowsResource(subject, "uns.read") {
			return nil, cluster.ErrUnauthorized
		}
		if op == "alarmsLocalRecordsAck" {
			if !permission.AllowsResource(subject, "uns.stream.manage") {
				return nil, cluster.ErrUnauthorized
			}
			var request struct {
				StreamID   int64  `json:"streamId,string"`
				InstanceID string `json:"instanceId"`
			}
			if unsv2.Decode(raw, &request) != nil || request.StreamID <= 0 || request.InstanceID == "" {
				return nil, ErrInvalid
			}
			if err := checkAlarmStreamAccess(ctx, subject.UserID, repo.FleetEngineerLocalNode, request.StreamID); err != nil {
				return nil, err
			}
			return app.AlarmCenter.AcknowledgeLocal(ctx, request.StreamID, request.InstanceID, subject.UserID)
		}
		var filter collectionalarmcenter.ListFilter
		if unsv2.Decode(raw, &filter) != nil || filter.StreamID <= 0 {
			return nil, ErrInvalid
		}
		if err := checkAlarmStreamAccess(ctx, subject.UserID, repo.FleetEngineerLocalNode, filter.StreamID); err != nil {
			return nil, err
		}
		return app.AlarmCenter.ListLocal(ctx, filter)
	}
	if op == "alarmsLocalRulesGet" || op == "alarmsLocalRulesPut" {
		return dispatchLocalAlarmRules(ctx, services, subject, op, raw)
	}
	if !license.Default().IsHost() || !app.Cluster.CollaborationEnabled() ||
		!permission.AllowsResource(subject, "cluster.edge.manage") {
		return nil, cluster.ErrUnauthorized
	}
	if op == "alarmsNotificationsGet" || op == "alarmsNotificationsPut" {
		return dispatchAlarmNotification(ctx, services, subject, op, raw)
	}
	var target struct {
		NodeID string `json:"nodeId"`
	}
	if json.Unmarshal(raw, &target) != nil || target.NodeID == "" || len(target.NodeID) > 128 || strings.TrimSpace(target.NodeID) != target.NodeID {
		return nil, ErrInvalid
	}
	if _, err := app.Cluster.FleetNode(ctx, target.NodeID, false); err != nil {
		return nil, err
	}
	if op != "alarmsRulesGet" && op != "alarmsRulesPut" && !app.CollectionAlarmCenterReady() {
		return nil, collectionalarmcenter.ErrUnavailable
	}
	switch op {
	case "alarmsRulesGet":
		var request struct {
			NodeID string `json:"nodeId"`
			alarmReadRequest
		}
		if unsv2.Decode(raw, &request) != nil {
			return nil, ErrInvalid
		}
		owner, err := request.owner(false)
		if err != nil {
			return nil, err
		}
		if err := request.authorize(ctx, subject, target.NodeID, owner); err != nil {
			return nil, err
		}
		raw, err := app.Cluster.CallFleetNode(ctx, target.NodeID, "alarms.rules.get", owner.resourceID(), request.alarmReadRequest)
		if err != nil {
			return nil, err
		}
		var snapshot alarmRuleSnapshot
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			return nil, err
		}
		if owner == (alarmOwner{}) {
			if err := snapshot.filterNodeRules(ctx, subject, target.NodeID); err != nil {
				return nil, err
			}
		}
		err = exposeRuleAudiences(ctx, target.NodeID, snapshot.Items, subject)
		return snapshot, err
	case "alarmsRulesPut":
		var request struct {
			NodeID string `json:"nodeId"`
			alarmRuleRequest
		}
		if unsv2.Decode(raw, &request) != nil {
			return nil, ErrInvalid
		}
		owner, err := request.owner(false)
		if err != nil || !owner.matches(request.Rule) {
			return nil, ErrInvalid
		}
		if err := authorizeAlarmRuleWrite(ctx, subject, target.NodeID, request.Rule); err != nil {
			return nil, err
		}
		if err := request.prepare(ctx, target.NodeID); err != nil {
			return nil, err
		}
		raw, err := app.Cluster.CallFleetNode(ctx, target.NodeID, "alarms.rules.put", owner.resourceID(), request.alarmRuleRequest)
		if err != nil {
			return nil, err
		}
		var saved collectionalarm.Rule
		if err := json.Unmarshal(raw, &saved); err != nil {
			return nil, err
		}
		return publicRule(ctx, target.NodeID, saved, nil)
	case "alarmsRecordsList":
		var request struct {
			NodeID string `json:"nodeId"`
			collectionalarmcenter.ListFilter
		}
		if unsv2.Decode(raw, &request) != nil {
			return nil, ErrInvalid
		}
		access, err := alarmRecordListAccess(ctx, subject, target.NodeID, request.ListFilter)
		if err != nil {
			return nil, err
		}
		request.ListFilter.Access = access
		return app.AlarmCenter.List(ctx, target.NodeID, request.ListFilter)
	case "alarmsRecordsAck":
		var request struct {
			NodeID     string `json:"nodeId"`
			InstanceID string `json:"instanceId"`
		}
		if unsv2.Decode(raw, &request) != nil {
			return nil, ErrInvalid
		}
		record, err := app.AlarmCenter.Record(ctx, target.NodeID, request.InstanceID)
		if err != nil {
			return nil, err
		}
		if err := authorizeAlarmRecordAccess(ctx, subject, target.NodeID, record.Rule); err != nil {
			return nil, err
		}
		return app.AlarmCenter.Acknowledge(ctx, target.NodeID, request.InstanceID, subject.UserID)
	}
	return nil, ErrInvalid
}

func dispatchAlarmNotification(ctx context.Context, services *svc.ServiceContext, subject contextx.Subject, op string, raw []byte) (any, error) {
	if !contextx.HasResource(subject, "notify.manage") {
		return nil, cluster.ErrUnauthorized
	}
	var request struct {
		collectionalarmcenter.Notification
		Revision *int64 `json:"revision"`
	}
	if op == "alarmsNotificationsGet" {
		var empty *struct{}
		if unsv2.Decode(raw, &empty) != nil || empty == nil {
			return nil, ErrInvalid
		}
	} else if unsv2.Decode(raw, &request) != nil || request.Revision == nil {
		return nil, ErrInvalid
	}

	if len(request.ConnectorIDs) > 0 && !permission.AllowsResource(subject, "system.connector.send") {
		return nil, cluster.ErrUnauthorized
	}
	app := services.App
	if !app.CollectionAlarmCenterReady() {
		return nil, collectionalarmcenter.ErrUnavailable
	}
	if request.Revision == nil {
		return app.AlarmCenter.GetNotification(ctx)
	}
	request.Notification.Revision = *request.Revision
	return app.AlarmCenter.PutNotification(ctx, request.Notification)
}

func dispatchLocalAlarmRules(ctx context.Context, services *svc.ServiceContext, subject contextx.Subject, op string, raw []byte) (any, error) {
	app := services.App
	if app.AlarmEdge == nil {
		return nil, ErrUnavailable
	}
	if op == "alarmsLocalRulesGet" {
		var scope alarmReadRequest
		if unsv2.Decode(raw, &scope) != nil {
			return nil, ErrInvalid
		}
		owner, err := scope.owner(true)
		if err != nil {
			return nil, err
		}
		if err := scope.authorize(ctx, subject, repo.FleetEngineerLocalNode, owner); err != nil {
			return nil, err
		}
		result, err := listAlarmRules(ctx, app.AlarmEdge, owner, scope.Points)
		if err != nil {
			return nil, err
		}
		if scope.Points != nil && scope.Points.PageOnly {
			return map[string]any{"pointPage": result["pointPage"]}, nil
		}
		err = exposeRuleAudiences(ctx, "", result["items"].([]collectionalarm.Rule), subject)
		return result, err
	}
	var envelope struct {
		Rule struct {
			Kind string `json:"kind"`
		} `json:"rule"`
	}
	if json.Unmarshal(raw, &envelope) == nil && envelope.Rule.Kind == "pointBatch" {
		return dispatchPointBatch(ctx, services, subject, raw)
	}
	var request alarmRuleRequest
	if unsv2.Decode(raw, &request) != nil {
		return nil, ErrInvalid
	}
	owner, err := request.owner(true)
	if err != nil || !owner.matches(request.Rule) {
		return nil, ErrInvalid
	}
	if err := authorizeAlarmRuleWrite(ctx, subject, repo.FleetEngineerLocalNode, request.Rule); err != nil {
		return nil, err
	}
	var target string
	if !license.Default().IsHost() && app.Cluster.CollaborationEnabled() {
		target, _ = app.Cluster.CollectionAlarmTarget()
	}
	if err := request.prepare(ctx, ""); err != nil {
		return nil, err
	}
	result, err := applyAlarmRule(ctx, app.AlarmEdge, request, owner, target)
	return publicRule(ctx, "", result, err)
}

func authorizeAlarmRuleWrite(ctx context.Context, subject contextx.Subject, node string, rule collectionalarm.Rule) error {
	if rule.Recipients != nil && len(rule.Recipients.ConnectorIDs) > 0 && !permission.AllowsResource(subject, "system.connector.send") {
		return cluster.ErrUnauthorized
	}
	if !alarmRuleAccess(subject, rule.Kind) {
		return cluster.ErrUnauthorized
	}
	streamID, _ := rule.Owner()
	return checkAlarmStreamAccess(ctx, subject.UserID, node, streamID)
}

func alarmRecordListAccess(ctx context.Context, subject contextx.Subject, node string, filter collectionalarmcenter.ListFilter) (*collectionalarmcenter.RecordAccess, error) {
	canReadStreams := permission.AllowsResource(subject, "uns.stream")
	canReadSources := permission.AllowsResource(subject, "uns.source")
	if filter.StreamID > 0 {
		if !canReadStreams {
			return nil, cluster.ErrUnauthorized
		}
		if err := checkAlarmStreamAccess(ctx, subject.UserID, node, filter.StreamID); err != nil {
			return nil, err
		}
	}
	var hidden []string
	if canReadStreams {
		ids, err := repo.RestrictedStreamIDs(ctx, subject.UserID, node)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			hidden = make([]string, len(ids))
			for i, id := range ids {
				hidden[i] = strconv.FormatInt(id, 10)
			}
		}
	}
	return &collectionalarmcenter.RecordAccess{
		Streams:         canReadStreams,
		Sources:         canReadSources,
		HiddenStreamIDs: hidden,
	}, nil
}

func authorizeAlarmRecordAccess(ctx context.Context, subject contextx.Subject, node string, rule collectionalarm.Rule) error {
	streamID, sourceID := rule.Owner()
	switch {
	case streamID > 0:
		if !permission.AllowsResource(subject, "uns.stream") {
			return cluster.ErrUnauthorized
		}
		return checkAlarmStreamAccess(ctx, subject.UserID, node, streamID)
	case sourceID > 0:
		if !permission.AllowsResource(subject, "uns.source") {
			return cluster.ErrUnauthorized
		}
		return nil
	default:
		return cluster.ErrUnauthorized
	}
}

func alarmRuleAccess(subject contextx.Subject, kind string) bool {
	switch kind {
	case collectionalarm.KindSourceWatch:
		return permission.AllowsResource(subject, "uns.source.manage")
	case collectionalarm.KindMissing, collectionalarm.KindQuality, collectionalarm.KindThreshold,
		collectionalarm.KindState, collectionalarm.KindRate, collectionalarm.KindStale,
		collectionalarm.KindFlat, collectionalarm.KindFrequency:
		return permission.AllowsResource(subject, "uns.stream.manage") && permission.AllowsResource(subject, "uns.read")
	default:
		return permission.AllowsResource(subject, "uns.stream.manage")
	}
}

func dispatchPeerAlarm(ctx context.Context, services *svc.ServiceContext, scope, resourceID string, raw []byte, claims cluster.FleetServiceClaims) (any, error) {
	if len(raw) > 512*1024 {
		return nil, ErrInvalid
	}
	app := services.App
	if scope == "alarms.ingest" {
		if resourceID != "node" {
			return nil, ErrInvalid
		}
		if !app.CollectionAlarmCenterReady() {
			return nil, collectionalarmcenter.ErrUnavailable
		}
		var request struct {
			Events []collectionalarm.Event `json:"events"`
		}
		if unsv2.Decode(raw, &request) != nil || len(request.Events) == 0 || len(request.Events) > 64 {
			return nil, ErrInvalid
		}
		target := cluster.AlarmDeliveryTarget(claims.Issuer, claims.Subject)
		for _, event := range request.Events {
			if event.Target != target {
				return nil, cluster.ErrUnauthorized
			}
		}
		accepted, err := app.AlarmCenter.Ingest(ctx, claims.Subject, request.Events)
		return map[string]any{"accepted": accepted}, err
	}
	edge := app.AlarmEdge
	if edge == nil {
		return nil, ErrUnavailable
	}
	if scope == "alarms.rules.get" {
		var request alarmReadRequest
		if unsv2.Decode(raw, &request) != nil {
			return nil, ErrInvalid
		}
		owner, err := request.owner(false)
		if err != nil || resourceID != owner.resourceID() {
			return nil, ErrInvalid
		}
		result, err := listAlarmRules(ctx, edge, owner, request.Points)
		if err != nil {
			return nil, err
		}
		items := result["items"].([]collectionalarm.Rule)
		for i := range items {
			items[i].LocalAudience = ""
		}
		return result, nil
	}
	var request alarmRuleRequest
	if scope != "alarms.rules.put" || unsv2.Decode(raw, &request) != nil {
		return nil, ErrInvalid
	}
	owner, err := request.owner(false)
	if err != nil || resourceID != owner.resourceID() || !owner.matches(request.Rule) {
		return nil, ErrInvalid
	}
	access, err := app.Cluster.FleetAccess()
	if err != nil {
		return nil, err
	}
	if !access.AllowMetadataWrite {
		return nil, cluster.ErrFleetMetadataNotAllowed
	}
	target, err := app.Cluster.CollectionAlarmTarget()
	if err != nil {
		return nil, err
	}
	if request.Rule.LocalAudience != "" || request.Rule.FleetAudience != "" || request.Rule.Recipients != nil {
		return nil, ErrInvalid
	}
	request.fleet = true
	result, err := applyAlarmRule(ctx, edge, request, owner, target)
	if err != nil {
		return nil, err
	}
	result.LocalAudience = ""
	return result, nil
}

type alarmRuleSnapshot struct {
	PointPage *repo.AlarmPointPage   `json:"pointPage,omitempty"`
	Items     []collectionalarm.Rule `json:"items"`
	Stale     []string               `json:"staleRuleIds"`
	Dropped   uint64                 `json:"droppedObservations"`
}

// An unscoped node snapshot mixes Source and Stream rules. Filter both the
// rules and their stale markers before resolving audiences in the center.
func (snapshot *alarmRuleSnapshot) filterNodeRules(ctx context.Context, subject contextx.Subject, node string) error {
	canReadStreams := permission.AllowsResource(subject, "uns.stream")
	canReadSources := permission.AllowsResource(subject, "uns.source")
	var hidden map[int64]bool
	if canReadStreams && slices.ContainsFunc(snapshot.Items, func(rule collectionalarm.Rule) bool { id, _ := rule.Owner(); return id > 0 }) {
		ids, err := repo.RestrictedStreamIDs(ctx, subject.UserID, node)
		if err != nil {
			return err
		}
		hidden = make(map[int64]bool, len(ids))
		for _, id := range ids {
			hidden[id] = true
		}
	}
	visible := make(map[string]bool, len(snapshot.Items))
	snapshot.Items = slices.DeleteFunc(snapshot.Items, func(rule collectionalarm.Rule) bool {
		streamID, sourceID := rule.Owner()
		if streamID > 0 && canReadStreams && !hidden[streamID] || sourceID > 0 && canReadSources {
			visible[rule.ID] = true
			return false
		}
		return true
	})
	snapshot.Stale = slices.DeleteFunc(snapshot.Stale, func(id string) bool { return !visible[id] })
	return nil
}

func listAlarmRules(ctx context.Context, edge *collectionalarm.Service, owner alarmOwner, points *alarmPointQuery) (map[string]any, error) {
	if err := owner.validate(ctx); err != nil {
		return nil, err
	}
	items := make([]collectionalarm.Rule, 0)
	ids := make(map[string]struct{})
	for _, rule := range edge.Rules() {
		if owner.matches(rule) {
			items = append(items, rule)
			ids[rule.ID] = struct{}{}
		}
	}
	stale := make([]string, 0)
	for _, id := range edge.StaleRuleIDs() {
		if _, ok := ids[id]; ok {
			stale = append(stale, id)
		}
	}
	result := map[string]any{"items": items, "droppedObservations": edge.Dropped(), "staleRuleIds": stale}
	if points != nil {
		page, err := points.list(ctx, owner.streamID, items)
		if err != nil {
			return nil, err
		}
		result["pointPage"] = page
	}
	return result, nil
}

func applyAlarmRule(ctx context.Context, edge *collectionalarm.Service, request alarmRuleRequest, owner alarmOwner, target string) (collectionalarm.Rule, error) {
	rule := request.Rule
	if request.ExpectedRevision == nil || *request.ExpectedRevision < 0 || rule.ValidateDraft() != nil {
		return collectionalarm.Rule{}, ErrInvalid
	}
	previous, exists := edge.Rule(rule.ID)
	if exists && (!owner.matches(previous) || previous.Kind != rule.Kind) {
		return collectionalarm.Rule{}, repo.ErrConflict
	}
	// A stale rule can be disabled or cleared using its saved binding. A new
	// state value still needs to match the current Sample schema.
	stateChanged := false
	if !rule.Enabled && exists && rule.Kind == collectionalarm.KindState && len(rule.StateValue) > 0 {
		state, _ := collectionalarm.DecodeStateValue(rule.StateValue)
		previousState, _ := collectionalarm.DecodeStateValue(previous.StateValue)
		stateChanged = state != previousState
	}
	if !rule.Enabled && exists && previous.Binding == rule.Binding && !stateChanged {
		if err := owner.validate(ctx); err != nil {
			return collectionalarm.Rule{}, err
		}
		if alarmCadenceFromEntry(rule.Kind) {
			rule.ExpectedIntervalMS = previous.ExpectedIntervalMS
		}
	} else if err := validateAlarmBinding(ctx, &rule); err != nil {
		return collectionalarm.Rule{}, err
	}
	if target != "" {
		if err := edge.SetTarget(target); err != nil {
			return collectionalarm.Rule{}, err
		}
	}
	rule, err := edge.PutWithAudience(rule, *request.ExpectedRevision, request.AudienceKey, request.fleet)
	switch {
	case errors.Is(err, collectionalarm.ErrConflict):
		return collectionalarm.Rule{}, repo.ErrConflict
	case errors.Is(err, collectionalarm.ErrInvalid):
		return collectionalarm.Rule{}, ErrInvalid
	case errors.Is(err, collectionalarm.ErrCapacity):
		return collectionalarm.Rule{}, ErrUnavailable
	}
	return rule, err
}
