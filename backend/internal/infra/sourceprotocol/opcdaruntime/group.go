package opcdaruntime

import (
	"context"
	"fmt"

	"github.com/oiweiwei/go-msrpc/msrpc/erref/hresult"
	"github.com/oiweiwei/go-opcda/opc/opcda"
	"github.com/oiweiwei/go-opcda/opc/opcda/iopcitemmgt/v0"
	"github.com/oiweiwei/go-opcda/opc/opcda/iopcserver/v0"
	"github.com/oiweiwei/go-opcda/opc/opcda/iopcsyncio/v0"
)

// opcGroup is the long-lived OPC DA group shared by reads and writes on a
// client connection. Reusing one group keeps item handles stable and preserves
// values on servers that scope item state to the group lifetime.
type opcGroup struct {
	server      iopcserver.ServerClient
	serverGroup uint32
	items       iopcitemmgt.ItemManagementClient
	sync        iopcsyncio.SyncIOClient
	handles     map[string]uint32
	nextClient  uint32
}

func (c *Client) getGroup(ctx context.Context) (*opcGroup, error) {
	if c.group != nil {
		return c.group, nil
	}
	server := c.opc.IPID(ctx, c.serverIPID).Server()
	group, err := server.AddGroup(ctx, &iopcserver.AddGroupRequest{
		This: c.this, Name: "tier0-group", Active: true, RequestedUpdateRate: 1000, ClientGroup: 1, RIID: iopcitemmgt.ItemManagementIID,
	})
	if err != nil {
		return nil, fmt.Errorf("opcda: add group: %w", err)
	}
	if group.Return != 0 {
		return nil, fmt.Errorf("opcda: add group: %w", hresult.FromCode(uint32(group.Return)))
	}
	if group.Unknown == nil || group.Unknown.InterfacePointer() == nil || group.Unknown.InterfacePointer().IPID() == nil {
		return nil, fmt.Errorf("opcda: add group returned no interface")
	}
	ipid := group.Unknown.InterfacePointer().IPID()
	syncIPID, err := c.queryInterface(ctx, ipid, iopcsyncio.SyncIOIID)
	if err != nil {
		return nil, fmt.Errorf("opcda: query sync interface: %w", err)
	}
	groupState := &opcGroup{
		server: server, serverGroup: group.ServerGroup,
		items:   c.opc.IPID(ctx, ipid).ItemManagement(),
		sync:    c.opc.IPID(ctx, syncIPID).SyncIO(),
		handles: make(map[string]uint32),
	}
	c.group = groupState
	return groupState, nil
}

// ensureHandles adds missing items to the shared group and returns one server
// handle or item-level error per requested item. added reports whether new
// items were activated so Read can wait for the first group update.
func (c *Client) ensureHandles(ctx context.Context, itemIDs []string) ([]uint32, []int32, bool, error) {
	group, err := c.getGroup(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	handles := make([]uint32, len(itemIDs))
	errorsByIndex := make([]int32, len(itemIDs))
	missing := make([]string, 0)
	seen := make(map[string]bool)
	for i, id := range itemIDs {
		if handle, ok := group.handles[id]; ok {
			handles[i] = handle
			continue
		}
		if !seen[id] {
			seen[id] = true
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return handles, errorsByIndex, false, nil
	}
	defs := make([]*opcda.ItemDefinition, len(missing))
	for i, id := range missing {
		group.nextClient++
		defs[i] = &opcda.ItemDefinition{ItemID: id, Active: true, Client: group.nextClient}
	}
	added, err := group.items.AddItems(ctx, &iopcitemmgt.AddItemsRequest{This: c.this, Count: uint32(len(defs)), ItemArray: defs})
	if err != nil {
		return nil, nil, false, fmt.Errorf("opcda: add items: %w", err)
	}
	if len(added.Errors) != len(missing) || len(added.AddResults) != len(missing) {
		return nil, nil, false, fmt.Errorf("opcda: invalid add items response")
	}
	itemErrors := make(map[string]int32, len(missing))
	for i, id := range missing {
		if added.Errors[i] < 0 {
			itemErrors[id] = added.Errors[i]
			continue
		}
		if added.AddResults[i] == nil {
			return nil, nil, false, fmt.Errorf("opcda: missing item handle")
		}
		group.handles[id] = added.AddResults[i].Server
	}
	for i, id := range itemIDs {
		if handle, ok := group.handles[id]; ok {
			handles[i] = handle
			continue
		}
		code, ok := itemErrors[id]
		if !ok {
			return nil, nil, false, fmt.Errorf("opcda: missing item error for %q", id)
		}
		errorsByIndex[i] = code
	}
	return handles, errorsByIndex, true, nil
}
