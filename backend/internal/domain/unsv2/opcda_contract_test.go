package unsv2

import "testing"

func TestOPCDADocumentCreateWithCredentialsContract(t *testing.T) {
	op, ok := FindResourceOperation("sourceDocumentCreate")
	if !ok {
		t.Fatal("source create operation missing")
	}
	body := []byte(`{"document":{"name":"DA","protocol":"opcda","endpoint":"opcda://device","runtimeLocation":"local","opcda":{"clsid":"D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001","itemIds":["Random.Int4"],"writableItemIds":["Random.Int4"]}},"credentials":{"kind":"basic","username":"test","secret":"test"},"idempotencyKey":"opcda-test"}`)
	if _, err := validateResourceRequest(op, body); err != nil {
		t.Fatalf("valid OPC DA create rejected: %v", err)
	}
	for name, body := range map[string]string{
		"sourceOpcdaServers":        `{"id":"123","timeoutMs":5000}`,
		"sourceOpcdaPointsDiscover": `{"id":"123","expectedRevision":1,"parentResourceRef":"opcda:"}`,
	} {
		operation, ok := FindResourceOperation(name)
		if !ok {
			t.Fatalf("%s operation missing", name)
		}
		if _, err := validateResourceRequest(operation, []byte(body)); err != nil {
			t.Fatalf("valid %s request rejected: %v", name, err)
		}
	}
}
