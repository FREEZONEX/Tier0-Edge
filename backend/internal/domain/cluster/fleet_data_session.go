package cluster

import (
	"backend/internal/fleetlink"
)

var dataLimits = fleetlink.DataLimits{Request: maxStorageRequestBytes, Response: collectionReceiptResponseBytes, Window: storageWindowMax}

func dataPath(scope string) string {
	switch scope {
	case "storage.definition":
		return "/api/node/v1/fleet/execution/storage/definition"
	case "storage.target":
		return "/api/node/v1/fleet/execution/storage/target"
	default:
		return ""
	}
}
