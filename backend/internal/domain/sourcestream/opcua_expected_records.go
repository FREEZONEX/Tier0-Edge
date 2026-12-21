package sourcestream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"backend/internal/repo"
)

// Only the verified, fixed single-table collector has a predictable output
// before the first write. Never infer record IDs from arbitrary scripts.
func FixedOPCUARecords(version repo.StreamVersion) []repo.ExpectedStreamPoint {
	if !strings.Contains(version.Document, `"namespaceUris"`) {
		return nil
	}
	manifest, err := version.ProgramV2Manifest()
	var def StreamDefinition
	if err != nil || decodeStoredProgram([]byte(version.Document), &def) != nil {
		return nil
	}
	plan := compileOPCUARecordProgram(def, manifest)
	if plan == nil || !plan.fixed || len(plan.outputs) != 1 {
		return nil
	}
	var namespaces map[string]string
	if json.Unmarshal(def.programBindings()[0].Acquisition["namespaceUris"], &namespaces) != nil {
		return nil
	}
	source := manifest.Sources[0]
	id, err := strconv.ParseInt(source.ID, 10, 64)
	if err != nil {
		return nil
	}
	var result []repo.ExpectedStreamPoint
	for _, ref := range source.Resources {
		node := strings.TrimPrefix(ref, "opcua:")
		ns := opcuaNamespaceIndex.FindString(node)
		index := strings.TrimSuffix(strings.TrimPrefix(ns, "ns="), ";")
		if index == "" {
			index = "0"
		}
		uri := namespaces[index]
		if uri == "" {
			continue
		}
		key, ok := opcuaProgramKey([]string{uri, strings.TrimPrefix(node, ns)})
		if !ok {
			continue
		}
		identity, ok := opcuaProgramKey([]any{id, key})
		if !ok {
			continue
		}
		hash := sha256.Sum256([]byte(identity))
		result = append(result, repo.ExpectedStreamPoint{CollectionID: plan.outputs[0], RecordID: hex.EncodeToString(hash[:]), Address: node})
	}
	return result
}
