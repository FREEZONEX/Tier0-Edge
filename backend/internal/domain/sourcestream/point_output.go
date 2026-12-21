package sourcestream

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"time"
)

type pointOutputConfig struct {
	Policy     pointReportPolicy            `json:"policy"`
	Overrides  map[string]pointReportPolicy `json:"overrides,omitempty"`
	Tags       []pointOutputTag             `json:"tags,omitempty"`
	byResource map[string][]pointOutputTag
}

func (c *pointOutputConfig) policy(key string) pointReportPolicy {
	if policy, ok := c.Overrides[key]; ok {
		return policy
	}
	return c.Policy
}

func (d *StreamDefinition) indexPointOutput() error {
	raw := d.Extensions["pointOutput"]
	if len(raw) == 0 {
		return nil
	}
	var c pointOutputConfig
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&c) != nil {
		return invalid("extensions.pointOutput", "invalid")
	}
	if err := c.Policy.validate(); err != nil {
		return err
	}
	tags := make(map[string]bool, len(c.Tags))
	c.byResource = make(map[string][]pointOutputTag)
	for _, tag := range c.Tags {
		if tags[tag.TagCode] {
			return invalid("extensions.pointOutput.tags", "duplicateOrEmpty")
		}
		if err := tag.validate(); err != nil {
			return err
		}
		if err := tag.validatePolicy(c.policy(tag.TagCode)); err != nil {
			return err
		}
		tags[tag.TagCode] = true
		c.byResource[tag.ResourceRef] = append(c.byResource[tag.ResourceRef], tag)
	}
	for key, policy := range c.Overrides {
		if err := policy.validate(); err != nil {
			return err
		}
		if len(tags) > 0 {
			if !tags[key] {
				return invalid("extensions.pointOutput.overrides", "undeclared")
			}
		} else {
			var id []string
			if json.Unmarshal([]byte(key), &id) != nil || len(id) != 2 || id[0] == "" || id[1] == "" {
				return invalid("extensions.pointOutput.overrides", "invalid")
			}
		}
	}
	d.pointOutput = &c
	return nil
}

// The filter belongs to one local acquisition entry, never to an action's
// destination or the physical watch (which other Streams may share).
func (p ExecutionPlan) validatePointOutput(source SourceDefinition) error {
	c := p.Definition.pointOutput
	if source.ConnectionRole() != ClientRole || len(p.Entry.ResourceRefs) == 0 || p.SourceAcquisitionKey() == "" {
		return invalid("extensions.pointOutput", "unsupported")
	}
	switch source.Protocol {
	case OPCUA:
		if len(c.Tags) != 0 {
			return invalid("extensions.pointOutput.tags", "unsupported")
		}
	case ModbusTCP, S7, BACnet, KNXnet, SNMP, ADS, EtherCAT, IOLink, KeyenceIV2, PROFINET, PROFIBUS:
		refs := newSourceResourceIndex(p.Entry.ResourceRefs)
		if len(refs.exact) != len(c.byResource) || len(c.Tags) == 0 {
			return invalid("extensions.pointOutput.tags", "manifestMismatch")
		}
		for ref := range c.byResource {
			if !refs.matches(ref) {
				return invalid("extensions.pointOutput.tags.resourceRef", "undeclared")
			}
		}
	default:
		return invalid("extensions.pointOutput", "unsupported")
	}
	return nil
}

func (p ExecutionPlan) HasPointOutput() bool {
	return p.Definition.pointOutput != nil
}

// PointOutput is confined to the serial acceptance loop of a single watch
// attempt and active release. A failed enqueue ends that attempt. Redelivery
// of accepted RAW envelopes does not run the filter a second time.
type PointOutput struct {
	config *pointOutputConfig
	points map[string]*outputPoint
}

type outputPoint struct {
	policy pointReportPolicy
	state  pointReportState
}

func (p ExecutionPlan) NewPointOutput() *PointOutput {
	if !p.HasPointOutput() {
		return nil
	}
	return &PointOutput{config: p.Definition.pointOutput, points: make(map[string]*outputPoint)}
}

func (o *PointOutput) Observe(input SourceInput, now time.Time) []SourceInput {
	return o.process(input, now, false)
}

func (o *PointOutput) process(input SourceInput, now time.Time, snapshot bool) []SourceInput {
	var out []SourceInput
	emit := func(key string, fields map[string]any, reading pointReading) {
		point := o.points[key]
		if point == nil {
			point = &outputPoint{policy: o.config.policy(key)}
			o.points[key] = point
		}
		reading.resource, reading.fields = input.ResourceRef, fields
		for _, r := range point.state.observe(point.policy, reading, now) {
			out = append(out, point.event(r, now))
		}
		if snapshot && point.state.window.valid > 0 {
			out = append(out, point.event(point.state.window.result(point.policy), now))
			point.state.window = pointReportWindow{}
		}
	}
	if len(o.config.Tags) > 0 {
		for _, tag := range o.config.byResource[input.ResourceRef] {
			emit(tag.TagCode, map[string]any{"recordId": tag.TagCode}, tag.reading(input))
		}
		return out
	}
	fields, ok := input.Data.(map[string]any)
	if !ok {
		return nil
	}
	node, _ := fields["nodeId"].(string)
	if node == "" {
		node = strings.TrimPrefix(input.ResourceRef, "opcua:")
	}
	uri, _ := fields["namespaceUri"].(string)
	// The namespace index can change on reconnect. If the server supplies no
	// URI, keep the index to avoid conflating two distinct namespaces.
	if uri != "" {
		node = opcuaNamespaceIndex.ReplaceAllString(node, "")
	}
	key, ok := opcuaProgramKey([]string{uri, node})
	if !ok {
		key = uri + "\x00" + node
	}
	emit(key, fields, pointEventReading(input, fields))
	return out
}

func pointEventReading(input SourceInput, fields map[string]any) pointReading {
	status, _ := fields["statusCode"].(string)
	if status == "" {
		status = "Good"
	}
	if (fields["good"] == false || fields["value"] == nil) && strings.HasPrefix(status, "Good") {
		status = "BadNoData"
	}
	at := input.ReceivedAt
	if t, ok := fields["sampleTime"].(int64); ok && t > 0 {
		at = t
	} else if t, ok := pointFloat(fields["sampleTime"]); ok && t > 0 {
		at = int64(t)
	}
	return pointReading{Value: fields["value"], Quality: status, SampleTime: at}
}

func (o *PointOutput) Tick(now time.Time) []SourceInput {
	var out []SourceInput
	for _, point := range o.points {
		for _, r := range point.state.tick(point.policy, now) {
			out = append(out, point.event(r, now))
		}
	}
	return out
}

// Disconnect ends this attempt. Never turn a transport failure into a fresh
// device value, nor reuse device timestamps from the preceding good sample.
func (o *PointOutput) Disconnect(now time.Time) []SourceInput {
	var out []SourceInput
	for _, point := range o.points {
		r := point.state.latest
		if !r.good() {
			continue
		}
		r.Quality, r.Reason, r.SampleTime = "BadNoCommunication", "quality", now.UnixMilli()
		event := point.event(r, now)
		fields := event.Data.(map[string]any)
		delete(fields, "sourceTimestamp")
		delete(fields, "serverTimestamp")
		delete(fields, "sourceStatusCode")
		delete(fields, "statusMessage")
		out = append(out, event)
	}
	clear(o.points)
	return out
}

func (point *outputPoint) event(r pointReading, now time.Time) SourceInput {
	data := maps.Clone(r.fields)
	quality := "good"
	if !r.good() {
		quality = "bad"
		if strings.HasPrefix(r.Quality, "Uncertain") {
			quality = "uncertain"
		}
		r.Value = nil
		if _, typed := data["sample"]; typed {
			data["sample"] = map[string]any{}
		}
	}
	data["value"], data["sampleTime"], data["reason"] = r.Value, r.SampleTime, r.Reason
	data["quality"], data["statusCode"], data["good"] = quality, r.Quality, r.good()
	if r.Reason == "window" {
		data["windowStart"], data["windowEnd"] = r.WindowStart, r.WindowEnd
		data["validCount"], data["badCount"] = r.ValidCount, r.BadCount
		if _, typed := data["sample"]; typed && point.policy.Aggregation != "last" {
			data["sample"] = map[string]any{"value": r.Value}
		}
	}
	return SourceInput{Data: data, ResourceRef: r.resource, ReceivedAt: now.UnixMilli()}
}
