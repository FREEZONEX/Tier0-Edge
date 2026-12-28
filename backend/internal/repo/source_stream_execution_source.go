package repo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strconv"

	"backend/internal/industrialread"
	"backend/internal/industrialread/wire"
	"backend/internal/sourceresource"
	"backend/internal/streamexec"
)

// These digests describe the exact connection and selected native resources at
// publication. They contain neither configuration values nor credentials.
type ProgramSourceContract struct {
	SourceID       int64                     `json:"sourceId,string"`
	SourceAlias    string                    `json:"sourceAlias,omitempty"`
	ConfigRevision int64                     `json:"configRevision"`
	Protocol       string                    `json:"protocol"`
	ConfigDigest   string                    `json:"configDigest"`
	Resources      []ProgramResourceContract `json:"resources"`
}

type ProgramResourceContract struct {
	Ref      string `json:"ref"`
	Digest   string `json:"digest"`
	Declared bool   `json:"declared,omitempty"`
}

func programJSONDigest(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", ErrInvalidArgument
	}
	raw, err = canonicalProgramJSON(raw)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

// DecodeProgramResources adds configured Modbus ranges and Salesforce business
// aliases backed by discovered object descriptors. Keep discovered JSON intact:
// publications freeze exact schema numbers and driver-specific metadata too.
func (source Source) DecodeProgramResources(target any) error {
	raw := []byte(source.Resources)
	if source.Protocol == "opcda" {
		return source.decodeOPCDAProgramResources(target)
	}
	if source.Protocol != "s7" && source.Protocol != "knxnet-ip" && source.Protocol != "snmp" && industrialread.Supports(source.Protocol) {
		return source.decodeIndustrialProgramResources(target)
	}
	switch source.Protocol {
	case "modbus-tcp", "oauth2", "s7", "knxnet-ip", "bacnet-ip", "snmp":
	default:
		return json.Unmarshal(raw, target)
	}
	var document struct {
		Modbus     *sourceresource.ModbusOptions `json:"modbus"`
		S7         *sourceresource.S7Options     `json:"s7"`
		KNX        *sourceresource.KNXOptions    `json:"knx"`
		BACnet     *sourceresource.BACnetOptions `json:"bacnet"`
		SNMP       *sourceresource.SNMPOptions   `json:"snmp"`
		SourceType string                        `json:"sourceType"`
	}
	if err := json.Unmarshal([]byte(source.Document), &document); err != nil {
		return err
	}
	salesforce := source.Protocol == "oauth2" && document.SourceType == "salesforce"
	hasDeclared := salesforce ||
		(source.Protocol == "modbus-tcp" && document.Modbus != nil && len(document.Modbus.Ranges) > 0) ||
		(source.Protocol == "s7" && document.S7 != nil && len(document.S7.Points) > 0) ||
		(source.Protocol == "knxnet-ip" && document.KNX != nil && len(document.KNX.Points) > 0) ||
		(source.Protocol == "bacnet-ip" && document.BACnet != nil && len(document.BACnet.Points) > 0) ||
		(source.Protocol == "snmp" && document.SNMP != nil && len(document.SNMP.Points) > 0)
	if !hasDeclared {
		return json.Unmarshal(raw, target)
	}
	var catalog []json.RawMessage
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return err
	}
	if catalog == nil {
		return ErrInvalidArgument
	}
	known := make(map[string]bool, len(catalog))
	for _, item := range catalog {
		var identity struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(item, &identity); err != nil {
			return err
		}
		known[identity.ID] = true
	}
	switch {
	case salesforce:
		for _, item := range append([]json.RawMessage(nil), catalog...) {
			var resource sourceresource.NativeResource
			if err := json.Unmarshal(item, &resource); err != nil {
				return err
			}
			ref := sourceresource.SalesforceObjectRef(resource)
			if ref == "" {
				continue
			}
			if known[ref] {
				return ErrInvalidArgument // Never substitute an ambiguous physical identity.
			}
			var alias map[string]json.RawMessage
			if err := json.Unmarshal(item, &alias); err != nil {
				return err
			}
			alias["id"], _ = json.Marshal(ref)
			encoded, err := json.Marshal(alias)
			if err != nil {
				return err
			}
			catalog = append(catalog, encoded)
			known[ref] = true
		}
	case source.Protocol == "modbus-tcp":
		for _, r := range document.Modbus.Ranges {
			if !known["modbus:"+r.ID] {
				item, err := json.Marshal(r.NativeResource(document.Modbus.UnitID))
				if err != nil {
					return err
				}
				catalog = append(catalog, item)
			}
		}
	case source.Protocol == "s7":
		for _, p := range document.S7.Points {
			if !known["s7:"+p.ID] {
				item, err := json.Marshal(p.NativeResource())
				if err != nil {
					return err
				}
				catalog = append(catalog, item)
			}
		}
	case source.Protocol == "knxnet-ip":
		for _, p := range document.KNX.Points {
			if !known["knx:"+p.ID] {
				item, err := json.Marshal(p.NativeResource())
				if err != nil {
					return err
				}
				catalog = append(catalog, item)
			}
		}
	case source.Protocol == "snmp":
		for _, p := range document.SNMP.Points {
			if !known["snmp:"+p.ID] {
				item, err := json.Marshal(p.NativeResource())
				if err != nil {
					return err
				}
				catalog = append(catalog, item)
			}
		}
	case source.Protocol == "bacnet-ip":
		for _, p := range document.BACnet.Points {
			if !known["bacnet:"+p.ID] {
				item, err := json.Marshal(p.NativeResource())
				if err != nil {
					return err
				}
				catalog = append(catalog, item)
			}
		}
	}
	data, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

// Source-owned industrial drivers declare their point tables in Source
// options. Synthesize the same descriptors the runtime driver exposes so
// publication, request policies, and execution agree without a prior browse.
func (source Source) decodeIndustrialProgramResources(target any) error {
	var document struct {
		Endpoint   string          `json:"endpoint"`
		Industrial json.RawMessage `json:"industrial"`
	}
	if err := json.Unmarshal([]byte(source.Document), &document); err != nil {
		return err
	}
	var options wire.Options
	if source.Protocol == "ads" {
		reader, err := industrialread.New(source.Protocol, document.Endpoint, document.Industrial)
		if err != nil {
			return err
		}
		options.Points = reader.Points()
	} else if len(document.Industrial) > 0 {
		if err := json.Unmarshal(document.Industrial, &options); err != nil {
			return err
		}
	}
	if len(options.Points) == 0 && source.Protocol != "ads" {
		return json.Unmarshal([]byte(source.Resources), target)
	}
	catalog := make([]sourceresource.NativeResource, 0, len(options.Points))
	for _, point := range options.Points {
		models := []sourceresource.AccessModel{sourceresource.Publish}
		if point.Writable {
			models = append(models, sourceresource.Subscribe)
		}
		count := point.Count
		if count == 0 {
			count = 1
		}
		metadata := map[string]any{
			"address": point.Address, "count": count, "writable": point.Writable,
			"readOnly": !point.Writable, "origin": "configured",
		}
		if point.WriteType != "" {
			metadata["writeType"] = point.WriteType
		}
		catalog = append(catalog, sourceresource.NativeResource{
			ID: string(source.Protocol) + ":" + point.ID, Name: point.ID, Models: models, Metadata: metadata,
		})
	}
	encoded, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, target)
}

// OPC DA declares its point set in the Source configuration. Synthesize the
// same descriptors before discovery has populated Source.resources, and keep
// them independent of optional UI metadata (such as canonical data types) so
// publication contracts stay stable across later discovery refreshes.
func (source Source) decodeOPCDAProgramResources(target any) error {
	var document struct {
		OPCDA *struct {
			ItemIDs         []string `json:"itemIds"`
			WritableItemIDs []string `json:"writableItemIds"`
		} `json:"opcda"`
	}
	if err := json.Unmarshal([]byte(source.Document), &document); err != nil {
		return err
	}
	if document.OPCDA == nil {
		return ErrInvalidArgument
	}
	writable := make(map[string]bool, len(document.OPCDA.WritableItemIDs))
	for _, itemID := range document.OPCDA.WritableItemIDs {
		writable[itemID] = true
	}
	catalog := make([]sourceresource.NativeResource, 0, len(document.OPCDA.ItemIDs))
	for _, itemID := range document.OPCDA.ItemIDs {
		canWrite := writable[itemID]
		models := []sourceresource.AccessModel{sourceresource.Publish, sourceresource.RequestReply}
		if canWrite {
			models = append(models, sourceresource.Subscribe)
		}
		catalog = append(catalog, sourceresource.NativeResource{
			ID: "opcda:" + itemID, Name: itemID, Models: models,
			Metadata: map[string]any{
				"itemId": itemID, "writable": canWrite, "readOnly": !canWrite, "origin": "configured",
			},
		})
	}
	encoded, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, target)
}

func declaredProgramResource(ref, configDigest string) ProgramResourceContract {
	hash := sha256.Sum256([]byte(configDigest + ":" + ref))
	return ProgramResourceContract{Ref: ref, Digest: hex.EncodeToString(hash[:]), Declared: true}
}

func programSourceContract(source Source, refs []string, declared ...string) (ProgramSourceContract, error) {
	result := ProgramSourceContract{SourceID: source.ID, ConfigRevision: source.ConfigRevision, Protocol: source.Protocol, Resources: []ProgramResourceContract{}}
	var configuration map[string]json.RawMessage
	var protocol string
	if source.ID <= 0 || source.ConfigRevision <= 0 || source.DeletedAt != 0 || source.DesiredState == "disabled" ||
		json.Unmarshal([]byte(source.Document), &configuration) != nil || configuration == nil ||
		json.Unmarshal(configuration["protocol"], &protocol) != nil || protocol == "" || protocol != source.Protocol {
		return result, ErrInvalidArgument
	}
	delete(configuration, "name")
	delete(configuration, "description")
	var err error
	result.ConfigDigest, err = programJSONDigest(configuration)
	if err != nil {
		return result, err
	}
	selected := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if ref == "" || selected[ref] {
			return result, ErrInvalidArgument
		}
		selected[ref] = true
	}
	// A configured acquisition is pinned to the Source document and reference.
	// Subsequent browsing may add a descriptor without changing that identity.
	for _, ref := range declared {
		if !selected[ref] {
			return result, ErrInvalidArgument
		}
		delete(selected, ref)
		result.Resources = append(result.Resources, declaredProgramResource(ref, result.ConfigDigest))
	}
	var catalog []map[string]json.RawMessage
	if len(selected) > 0 && (source.DecodeProgramResources(&catalog) != nil || catalog == nil) {
		return result, ErrInvalidArgument
	}
	seen := map[string]bool{}
	for _, resource := range catalog {
		var ref string
		if json.Unmarshal(resource["id"], &ref) != nil || !selected[ref] {
			continue
		}
		if seen[ref] {
			return result, ErrInvalidArgument
		}
		seen[ref] = true
		delete(resource, "name")
		var models []string
		if json.Unmarshal(resource["models"], &models) != nil || len(models) == 0 {
			return result, ErrInvalidArgument
		}
		sort.Strings(models)
		resource["models"], _ = json.Marshal(models)
		if raw, ok := resource["metadata"]; ok {
			var metadata map[string]json.RawMessage
			if json.Unmarshal(raw, &metadata) != nil {
				return result, ErrInvalidArgument
			}
			delete(metadata, "metadataVerifiedAt")
			if protocol == "mqtt" {
				delete(metadata, "observed") // Discovery traffic is not a resource capability.
			}
			if len(metadata) == 0 {
				delete(resource, "metadata")
			} else {
				resource["metadata"], _ = json.Marshal(metadata)
			}
		}
		digest, err := programJSONDigest(resource)
		if err != nil {
			return result, err
		}
		result.Resources = append(result.Resources, ProgramResourceContract{Ref: ref, Digest: digest})
	}
	if len(seen) != len(selected) {
		return result, ErrInvalidArgument
	}
	sort.Slice(result.Resources, func(i, j int) bool { return result.Resources[i].Ref < result.Resources[j].Ref })
	return result, nil
}

func freezeProgramSourceContracts(version StreamVersion, sources []Source) ([]ProgramSourceContract, error) {
	snapshots, err := version.Sources()
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]Source, len(sources))
	for _, source := range sources {
		byID[source.ID] = source
	}
	var contracts []ProgramSourceContract
	for _, snapshot := range snapshots {
		source, ok := byID[snapshot.SourceID]
		if !ok || source.ConfigRevision != snapshot.ConfigRevision {
			return nil, ErrConflict
		}
		contract, err := programSourceContract(source, snapshot.Resources, snapshot.DeclaredResources...)
		if err != nil {
			return nil, err
		}
		contract.SourceAlias = snapshot.programSourceAlias()
		contracts = append(contracts, contract)
	}
	sort.Slice(contracts, func(i, j int) bool { return programSourceContractLess(contracts[i], contracts[j]) })
	return contracts, nil
}

func programSourceContractLess(a, b ProgramSourceContract) bool {
	if a.SourceID == b.SourceID {
		return a.SourceAlias < b.SourceAlias
	}
	return a.SourceID < b.SourceID
}

func validateProgramSourceContracts(version StreamVersion, contracts []ProgramSourceContract) error {
	snapshots, err := version.Sources()
	if err != nil || len(snapshots) != len(contracts) {
		return ErrInvalidArgument
	}
	byKey := make(map[string]StreamSourceSnapshot, len(snapshots))
	for _, snapshot := range snapshots {
		byKey[streamexec.SourceKey(strconv.FormatInt(snapshot.SourceID, 10), snapshot.programSourceAlias())] = snapshot
	}
	validDigest := func(value string) bool {
		raw, err := hex.DecodeString(value)
		return err == nil && len(raw) == sha256.Size && hex.EncodeToString(raw) == value
	}
	var previous ProgramSourceContract
	for _, contract := range contracts {
		snapshot, ok := byKey[streamexec.SourceKey(strconv.FormatInt(contract.SourceID, 10), contract.SourceAlias)]
		if !ok || !programSourceContractLess(previous, contract) || contract.ConfigRevision != snapshot.ConfigRevision || contract.Protocol == "" ||
			!validDigest(contract.ConfigDigest) || contract.Resources == nil || len(contract.Resources) != len(snapshot.Resources) {
			return ErrInvalidArgument
		}
		previous = contract
		refs := append([]string(nil), snapshot.Resources...)
		sort.Strings(refs)
		declared := make(map[string]bool, len(snapshot.DeclaredResources))
		for _, ref := range snapshot.DeclaredResources {
			if declared[ref] {
				return ErrInvalidArgument
			}
			declared[ref] = true
		}
		for i, resource := range contract.Resources {
			if refs[i] != resource.Ref || !validDigest(resource.Digest) || resource.Declared != declared[resource.Ref] ||
				(resource.Declared && resource != declaredProgramResource(resource.Ref, contract.ConfigDigest)) {
				return ErrInvalidArgument
			}
			delete(declared, resource.Ref)
		}
		if len(declared) != 0 {
			return ErrInvalidArgument
		}
	}
	return nil
}

func (contract ProgramSourceContract) validate(source Source) error {
	if source.Protocol == "opcua" && len(contract.Resources) >= 256 {
		return validateLargeProgramSourceContract(contract, source)
	}
	return contract.validateUncached(source)
}

func (contract ProgramSourceContract) validateUncached(source Source) error {
	refs := make([]string, 0, len(contract.Resources))
	var declared []string
	for _, resource := range contract.Resources {
		refs = append(refs, resource.Ref)
		if resource.Declared {
			declared = append(declared, resource.Ref)
		}
	}
	current, err := programSourceContract(source, refs, declared...)
	current.SourceAlias = contract.SourceAlias
	if err != nil || !reflect.DeepEqual(current, contract) {
		return ErrConflict
	}
	return nil
}

func (p ProgramExecutionPlan) validateSource(source Source) error {
	if p.Contract == programExecutionPlanLegacyContract {
		return nil
	}
	found := false
	for _, contract := range p.Sources {
		if contract.SourceID == source.ID {
			found = true
			if err := contract.validate(source); err != nil {
				return err
			}
		}
	}
	if !found {
		return ErrConflict
	}
	return nil
}

// ValidateProgramExecutionSource preserves legacy execution while requiring a
// v2 publication's physical resource identity before a new host call.
func (v StreamVersion) ValidateProgramExecutionSource(source Source) error {
	plan, err := v.ProgramExecutionPlan()
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return plan.validateSource(source)
}

func (v StreamVersion) ValidateProgramExecutionSources(sources []Source) error {
	return v.validateExecutionSources(sources)
}

func (v StreamVersion) validateExecutionSources(sources []Source) error {
	key, size, eligible := executionSourcesCacheKey(v, sources)
	if eligible && executionSourcesCacheContains(key) {
		return nil
	}
	plan, err := v.ProgramExecutionPlan()
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, contract := range plan.Sources {
		found := false
		for _, source := range sources {
			if source.ID == contract.SourceID {
				found = true
				if err := contract.validate(source); err != nil {
					return err
				}
			}
		}
		if !found {
			return ErrConflict
		}
	}
	if eligible {
		executionSourcesCacheAdd(key, size)
	}
	return nil
}
