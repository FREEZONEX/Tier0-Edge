package sparkplug

import (
	"backend/internal/infra/sparkplug/wire"
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestStatefulLifecycle(t *testing.T) {
	var d Decoder
	frame := func(kind string, seq uint64, metrics ...*wire.Payload_Metric) Event {
		t.Helper()
		raw, e := proto.Marshal(&wire.Payload{Seq: proto.Uint64(seq), Metrics: metrics})
		if e != nil {
			t.Fatal(e)
		}
		out, e := d.Decode("spBv1.0/G/"+kind+"/N", raw, false)
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	bd := &wire.Payload_Metric{Name: proto.String("bdSeq"), Datatype: proto.Uint32(8), Value: &wire.Payload_Metric_LongValue{LongValue: 2}}
	m := &wire.Payload_Metric{Name: proto.String("parts"), Alias: proto.Uint64(1), Datatype: proto.Uint32(8), Value: &wire.Payload_Metric_LongValue{LongValue: 1 << 60}}
	if got := frame("NBIRTH", 0, bd, m); got.State != "online" || got.Metrics[1].Value != "1152921504606846976" {
		t.Fatal(got)
	}
	data := &wire.Payload_Metric{Alias: proto.Uint64(1), Value: &wire.Payload_Metric_LongValue{LongValue: 5}}
	if got := frame("NDATA", 1, data); got.State != "data" || got.Metrics[0].Name != "parts" {
		t.Fatal(got)
	}
	if got := frame("NDATA", 3, data); got.State != "needs-rebirth" {
		t.Fatal(got)
	}
	if got := frame("NDATA", 4, data); got.State != "needs-rebirth" {
		t.Fatal(got)
	}
	frame("NBIRTH", 0, bd, m)
	if got := frame("NDEATH", 0, bd); got.State != "offline" {
		t.Fatal(got)
	}
	if !LifecycleFilter("spBv1.0/G/#") || LifecycleFilter("spBv1.0/G/DDATA/N/#") {
		t.Fatal("invalid lifecycle filter result")
	}
}
