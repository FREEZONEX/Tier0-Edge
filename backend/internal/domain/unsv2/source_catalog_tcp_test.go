package unsv2

import (
	"fmt"
	"reflect"
	"testing"
)

func TestTCPProtocolCatalogAdvertisesReceiveOnly(t *testing.T) {
	catalog := sourceProtocolCatalog(nil)
	if catalog == nil {
		t.Fatal("source protocol catalog unavailable")
	}
	for _, entry := range catalog["list"].([]map[string]any) {
		if fmt.Sprint(entry["id"]) == "tcp" {
			if !reflect.DeepEqual(entry["operations"], []string{"health", "receive"}) {
				t.Fatalf("unexpected TCP operations: %v", entry["operations"])
			}
			return
		}
	}
	t.Fatal("TCP protocol missing from catalog")
}
