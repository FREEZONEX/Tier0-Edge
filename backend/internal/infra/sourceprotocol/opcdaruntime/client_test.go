package opcdaruntime

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/oiweiwei/go-msrpc/dcerpc"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom/oaut"
	"github.com/oiweiwei/go-msrpc/msrpc/erref/hresult"
	"github.com/oiweiwei/go-opcda/opc/opcda"
	"github.com/oiweiwei/go-opcda/opc/opcda/iopcbrowseserveraddressspace/v0"
)

func TestBrowseMergesBranchAndItemRolesByItemID(t *testing.T) {
	for _, branchFirst := range []bool{true, false} {
		branch := BrowseNode{Name: "Pressure", ItemID: "Plant.Pressure", HasChildren: true}
		leaf := BrowseNode{Name: "Sensor", ItemID: branch.ItemID, IsItem: true}
		first, second := branch, leaf
		if !branchFirst {
			first, second = second, first
		}
		other := BrowseNode{Name: first.Name, ItemID: "Other.Pressure", IsItem: true}
		index := make(map[string]int)
		var nodes []BrowseNode
		for _, node := range []BrowseNode{first, other, second, first, second} {
			nodes = mergeBrowseNode(nodes, index, node)
		}
		want := BrowseNode{Name: first.Name, ItemID: first.ItemID, HasChildren: true, IsItem: true}
		if len(nodes) != 2 || nodes[0] != want || nodes[1] != other {
			t.Fatalf("branchFirst=%v: unexpected merged nodes %+v", branchFirst, nodes)
		}
	}
}

func TestConnectRejectsInvalidConfigurationWithoutExposingCredentials(t *testing.T) {
	valid := Config{Host: "127.0.0.1", CLSID: "F8582CF2-88FB-11D0-B850-00C0F0104305", Username: "test-user", Password: "secret-password", Timeout: time.Second}
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"empty host", func(c *Config) { c.Host = "" }},
		{"empty CLSID", func(c *Config) { c.CLSID = "" }},
		{"invalid CLSID", func(c *Config) { c.CLSID = "invalid" }},
		{"empty username", func(c *Config) { c.Username = "" }},
		{"empty password", func(c *Config) { c.Password = "" }},
		{"zero timeout", func(c *Config) { c.Timeout = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.change(&cfg)
			client, err := Connect(context.Background(), cfg)
			if err == nil || client != nil {
				t.Fatalf("expected invalid configuration error, got client=%v error=%v", client, err)
			}
			if strings.Contains(err.Error(), valid.Password) {
				t.Fatal("error exposed password")
			}
		})
	}
}

func TestTargetCredentialsDoNotReverseLookupIPWithoutDomain(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		host    string
		user    string
		domain  string
		account string
	}{
		{"ipv4 local account", "10.42.0.144", "Administrator", ".", "Administrator"},
		{"ipv6 local account", "2001:db8::10", "Administrator", ".", "Administrator"},
		{"explicit domain", "10.42.0.144", `TEST\operator`, "TEST", "operator"},
		{"explicit upn", "10.42.0.144", "operator@example.com", "example.com", "operator"},
		{"hostname derives domain", "dc.example.com", "operator", "example.com", "operator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			creds, target, err := targetCredentials(ctx, Config{
				Host: tc.host, Username: tc.user, Password: "secret-password", Timeout: time.Second,
			})
			if err != nil {
				t.Fatalf("target credentials: %v", err)
			}
			if creds.Domain != tc.domain || creds.Username != tc.account {
				t.Fatalf("credentials domain=%q user=%q, want domain=%q user=%q", creds.Domain, creds.Username, tc.domain, tc.account)
			}
			if target.Address() != tc.host {
				t.Fatalf("target address=%q, want %q", target.Address(), tc.host)
			}
		})
	}
}

func TestReadRejectsInvalidRequests(t *testing.T) {
	client := &Client{}
	for _, items := range [][]string{nil, {""}, {"  "}, make([]string, 1025)} {
		if _, err := client.Read(context.Background(), items); err == nil {
			t.Fatalf("expected error for %d invalid items", len(items))
		}
	}
	client.Close(context.Background())
	client.Close(context.Background())
	if _, err := client.Read(context.Background(), []string{"valid"}); err == nil {
		t.Fatal("closed client accepted a read")
	}
}

func TestDecodeVariantValueConvertsVariantBoolAndStrings(t *testing.T) {
	boolVariant := func(v int16) *oaut.Variant {
		return &oaut.Variant{VT: uint16(oaut.VarEnumBool), VarUnion: &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Bool{Bool: v}}}
	}
	if got := decodeVariantValue(boolVariant(-1)); got != true {
		t.Fatalf("VARIANT_BOOL -1 decoded as %#v, want true", got)
	}
	if got := decodeVariantValue(boolVariant(0)); got != false {
		t.Fatalf("VARIANT_BOOL 0 decoded as %#v, want false", got)
	}
	str := &oaut.Variant{VT: uint16(oaut.VarEnumString), VarUnion: &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_BSTR{BSTR: &oaut.String{Data: "hello-opcda"}}}}
	if got := decodeVariantValue(str); got != "hello-opcda" {
		t.Fatalf("BSTR decoded as %#v", got)
	}
	num := &oaut.Variant{VT: uint16(oaut.VarEnumI4), VarUnion: &oaut.Variant_VarUnion{Value: &oaut.Variant_VarUnion_Long{Long: 4321}}}
	if got := decodeVariantValue(num); got != int32(4321) {
		t.Fatalf("VT_I4 decoded as %#v", got)
	}
	if decodeVariantValue(nil) != nil {
		t.Fatal("nil variant decoded")
	}
}

type browseRootFake struct {
	directions    []opcda.BrowseDirection
	upsBeforeRoot int
	rootErr       error
}

func (f *browseRootFake) ChangeBrowsePosition(_ context.Context, req *iopcbrowseserveraddressspace.ChangeBrowsePositionRequest, _ ...dcerpc.CallOption) (*iopcbrowseserveraddressspace.ChangeBrowsePositionResponse, error) {
	f.directions = append(f.directions, req.BrowseDirection)
	if req.BrowseDirection == opcda.BrowseDirectionUp && f.upsBeforeRoot > 0 {
		f.upsBeforeRoot--
		return &iopcbrowseserveraddressspace.ChangeBrowsePositionResponse{}, nil
	}
	if f.rootErr != nil {
		return nil, f.rootErr
	}
	return nil, hresult.EFail
}

func TestResetBrowsePositionWalksUpToRoot(t *testing.T) {
	for _, rootErr := range []error{hresult.EFail, hresult.EInvalidarg} {
		t.Run(rootErr.Error(), func(t *testing.T) {
			fake := &browseRootFake{upsBeforeRoot: 2, rootErr: rootErr}
			if err := resetOPCDABrowseToRoot(context.Background(), nil, fake); err != nil {
				t.Fatalf("reset failed: %v", err)
			}
			if len(fake.directions) != 3 {
				t.Fatalf("walked %v, want two successful ups and one root stop", fake.directions)
			}
			for _, direction := range fake.directions {
				if direction != opcda.BrowseDirectionUp {
					t.Fatalf("unexpected browse direction %v", direction)
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := resetOPCDABrowseToRoot(ctx, nil, &browseRootFake{upsBeforeRoot: 2}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled reset returned %v", err)
	}
}

func TestResetBrowsePositionPropagatesNonRootErrors(t *testing.T) {
	failure := errors.New("rpc transport failed")
	fake := &browseRootFake{upsBeforeRoot: 1, rootErr: failure}
	if err := resetOPCDABrowseToRoot(context.Background(), nil, fake); !errors.Is(err, failure) {
		t.Fatalf("reset error = %v, want %v", err, failure)
	}
	if len(fake.directions) != 2 {
		t.Fatalf("walked %v, want one success followed by propagated failure", fake.directions)
	}
}
