package unsmeta

import "slices"

// Replicated local Collections send the validated, locked Record after-image.
// Both point-table generators may omit optional metadata. The point identity,
// sample shape and exact legacy field names distinguish their cleanup from an
// arbitrary patch. Explicit cloud outputs cannot perform this cleanup.
func collectorSnapshotCleanup(write ProgramWrite) bool {
	record := write.Value.Record
	nodeID, _ := record["nodeId"].(string)
	_, named := record["name"].(string)
	if write.Mode != "upsert" || write.Value.Sample == nil || !named || nodeID == "" {
		return false
	}
	fields := []string{"name", "nodeId", "unit", "namespaceUri"}
	switch {
	case slices.Equal(write.Unset, []string{"current"}):
		_, number := write.Value.Sample["numberValue"]
		_, boolean := write.Value.Sample["booleanValue"]
		_, text := write.Value.Sample["textValue"]
		if len(write.Value.Sample) != 1 || !(number || boolean || text) {
			return false
		}
	case slices.Equal(write.Unset, []string{"current", "quality"}):
		schema, _ := record["sampleSchema"].(map[string]any)
		if schema["type"] != "object" {
			return false
		}
		fields = append(fields, "dataType", "valueRank", "address", "writable", "sampleSchema")
	default:
		return false
	}
	for key := range record {
		if !slices.Contains(fields, key) {
			return false
		}
	}
	return true
}
