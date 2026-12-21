package opcdaruntime

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"
)

func TestRemoteSimulatorAcceptance(t *testing.T) {
	host := os.Getenv("OPCDA_TEST_HOST")
	if host == "" {
		t.Skip("set OPCDA_TEST_HOST, OPCDA_TEST_CLSID, OPCDA_TEST_USER and OPCDA_TEST_PASSWORD")
	}
	clsid := os.Getenv("OPCDA_TEST_CLSID")
	user := os.Getenv("OPCDA_TEST_USER")
	password := os.Getenv("OPCDA_TEST_PASSWORD")
	if clsid == "" || user == "" || password == "" {
		t.Fatal("remote simulator credentials and CLSID are required")
	}

	items := []string{
		"Random.Real8", "Random.Real4", "Random.Int4",
		"Signals.Sine", "Signals.Sawtooth", "Signals.Square", "Signals.Triangle", "Signals.Ramp",
		"Bucket Brigade.Int4", "Bucket Brigade.Real8", "Bucket Brigade.Boolean", "Bucket Brigade.String",
		"Plant.Reactor1.Temperature", "Plant.Reactor1.Pressure", "Plant.Reactor1.Level",
		"Plant.Reactor2.Temperature", "Plant.Reactor2.Pressure", "Plant.Reactor2.Flow",
	}

	connect := func() *Client {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		client, err := Connect(ctx, Config{Host: host, CLSID: clsid, Username: user, Password: password, Timeout: 10 * time.Second})
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		return client
	}

	read := func(stage string, client *Client) map[string]Reading {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		readings, err := client.Read(ctx, items)
		if err != nil {
			t.Fatalf("%s read: %v", stage, err)
		}
		if len(readings) != len(items) {
			t.Fatalf("%s: expected %d readings, got %d", stage, len(items), len(readings))
		}
		byID := make(map[string]Reading, len(readings))
		for _, reading := range readings {
			byID[reading.ItemID] = reading
			if reading.HRESULT < 0 || reading.QualityWord != 192 || reading.Quality != QualityGood || reading.Value == nil || reading.SourceTimestamp.IsZero() {
				t.Fatalf("%s: invalid reading for %s: %+v", stage, reading.ItemID, reading)
			}
			t.Logf("%s %s: value=%v quality=%d timestamp=%s", stage, reading.ItemID, reading.Value, reading.QualityWord, reading.SourceTimestamp.Format(time.RFC3339Nano))
		}
		for _, item := range items {
			if _, ok := byID[item]; !ok {
				t.Fatalf("%s: missing item %s", stage, item)
			}
		}
		return byID
	}

	client := connect()
	first := read("first", client)
	time.Sleep(1500 * time.Millisecond)
	second := read("second", client)
	for _, item := range []string{"Plant.Reactor1.Temperature", "Plant.Reactor1.Pressure"} {
		if reflect.DeepEqual(first[item].Value, second[item].Value) {
			t.Fatalf("%s did not change between reads: %v", item, first[item].Value)
		}
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	client.Close(closeCtx)
	closeCancel()

	client = connect()
	read("after-reconnect", client)
	browseCtx, browseCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer browseCancel()
	nodes, err := client.Browse(browseCtx, "", "")
	if err != nil {
		t.Fatalf("browse: %v", err)
	}
	browsed := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		browsed[node.ItemID] = true
	}
	for _, item := range items {
		if !browsed[item] {
			t.Fatalf("browse missing %s", item)
		}
	}
	if len(nodes) < len(items) {
		t.Fatalf("browse returned %d nodes, expected at least %d", len(nodes), len(items))
	}
	writeCtx, writeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer writeCancel()
	results, err := client.Write(writeCtx, []string{"Bucket Brigade.Int4"}, []any{int32(7)})
	if err != nil || len(results) != 1 || results[0].HRESULT < 0 {
		t.Fatalf("write: results=%+v err=%v", results, err)
	}
	afterWrite, err := client.Read(writeCtx, []string{"Bucket Brigade.Int4"})
	if err != nil || len(afterWrite) != 1 || afterWrite[0].HRESULT < 0 {
		t.Fatalf("read after write: readings=%+v err=%v", afterWrite, err)
	}
	if got, ok := afterWrite[0].Value.(int32); !ok || got != 7 {
		t.Fatalf("read after write: got value %#v, want 7", afterWrite[0].Value)
	}
	closeCtx, closeCancel = context.WithTimeout(context.Background(), 5*time.Second)
	client.Close(closeCtx)
	closeCancel()

	listCtx, listCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer listCancel()
	servers, err := ListServers(listCtx, Config{Host: host, CLSID: clsid, Username: user, Password: password, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("list servers: %v", err)
	}
	found := false
	for _, server := range servers {
		if server.CLSID == clsid {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("OPCEnum did not return configured simulator CLSID %s: %+v", clsid, servers)
	}
	fmt.Println("remote OPC DA simulator acceptance passed")
}
