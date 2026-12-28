package opcdaruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/oiweiwei/go-msrpc/dcerpc"
	dcom "github.com/oiweiwei/go-msrpc/msrpc/dcom"
	ienumstring "github.com/oiweiwei/go-msrpc/msrpc/dcom/urlmon/ienumstring/v0"
	"github.com/oiweiwei/go-msrpc/msrpc/erref/hresult"
	"github.com/oiweiwei/go-opcda/opc/opcda"
	"github.com/oiweiwei/go-opcda/opc/opcda/iopcbrowseserveraddressspace/v0"
)

// BrowseNode describes one entry in the OPC DA server address space. Branch
// nodes must be browsed with their ItemID to discover children.
type BrowseNode struct {
	Name        string `json:"name"`
	ItemID      string `json:"itemId"`
	IsItem      bool   `json:"isItem"`
	HasChildren bool   `json:"hasChildren"`
}

// A hierarchical server may return the same ItemID in both branch and leaf
// enumerations. Keep its first name and position, and expose both roles.
func mergeBrowseNode(nodes []BrowseNode, index map[string]int, node BrowseNode) []BrowseNode {
	if i, ok := index[node.ItemID]; ok {
		nodes[i].IsItem = nodes[i].IsItem || node.IsItem
		nodes[i].HasChildren = nodes[i].HasChildren || node.HasChildren
		return nodes
	}
	index[node.ItemID] = len(nodes)
	return append(nodes, node)
}

// Browse lists the children of branch using the OPC DA address-space browser.
// An empty branch browses the root. The server determines whether the
// namespace is flat or hierarchical.
func (c *Client) Browse(ctx context.Context, branch, filter string) ([]BrowseNode, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, fmt.Errorf("opcda: client closed")
	}
	branch = strings.TrimSpace(branch)
	if len(branch) > 1024 || !utf8.ValidString(branch) || len(filter) > 128 || !utf8.ValidString(filter) {
		return nil, fmt.Errorf("opcda: invalid browse request")
	}
	browseIPID, err := c.queryInterface(ctx, c.serverIPID, iopcbrowseserveraddressspace.BrowseServerAddressSpaceIID)
	if err != nil {
		return nil, fmt.Errorf("opcda: query browse interface: %w", err)
	}
	browse := c.opc.IPID(ctx, browseIPID).BrowseServerAddressSpace()
	if branch == "" {
		// The address-space cursor is server-side state shared by calls on the
		// same interface. A root browse must walk back up instead of assuming
		// the previous browse left the cursor at the root.
		if c.browseNested {
			if err := resetOPCDABrowseToRoot(ctx, c.this, browse); err != nil {
				return nil, err
			}
			c.browseNested = false
		}
	} else {
		if _, err := browse.ChangeBrowsePosition(ctx, &iopcbrowseserveraddressspace.ChangeBrowsePositionRequest{
			This:            c.this,
			BrowseDirection: opcda.BrowseDirectionTo,
			String:          branch,
		}); err != nil {
			return nil, fmt.Errorf("opcda: change browse position: %w", err)
		}
		c.browseNested = true
	}

	var filters []opcda.BrowseType
	org, orgErr := browse.QueryOrganization(ctx, &iopcbrowseserveraddressspace.QueryOrganizationRequest{This: c.this})
	if orgErr == nil && org != nil && org.NamespaceType == opcda.NamespaceTypeFlat {
		filters = []opcda.BrowseType{opcda.BrowseTypeFlat}
	} else {
		filters = []opcda.BrowseType{opcda.BrowseTypeBranch, opcda.BrowseTypeLeaf}
	}
	nodes := make([]BrowseNode, 0)
	index := make(map[string]int)
	appendFilter := func(filterType opcda.BrowseType) error {
		res, err := browse.BrowseOPCItemIDs(ctx, &iopcbrowseserveraddressspace.BrowseOPCItemIDsRequest{
			This:             c.this,
			BrowseFilterType: filterType,
			FilterCriteria:   filter,
		})
		if err != nil {
			return err
		}
		if res == nil || res.IEnumString == nil || res.IEnumString.InterfacePointer() == nil || res.IEnumString.InterfacePointer().IPID() == nil {
			return nil
		}
		names, err := c.enumBrowseStrings(ctx, res.IEnumString.InterfacePointer().IPID())
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == "" {
				continue
			}
			itemID := name
			if resolved, err := browse.GetItemID(ctx, &iopcbrowseserveraddressspace.GetItemIDRequest{This: c.this, ItemDataID: name}); err == nil && resolved != nil && resolved.ItemID != "" {
				itemID = resolved.ItemID
			}
			nodes = mergeBrowseNode(nodes, index, BrowseNode{
				Name: name, ItemID: itemID,
				IsItem:      filterType != opcda.BrowseTypeBranch,
				HasChildren: filterType == opcda.BrowseTypeBranch,
			})
		}
		return nil
	}
	var firstErr error
	for _, filterType := range filters {
		if err := appendFilter(filterType); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(nodes) == 0 && len(filters) == 2 && firstErr == nil {
		if err := appendFilter(opcda.BrowseTypeFlat); err != nil {
			firstErr = err
		}
	}
	if len(nodes) == 0 && firstErr != nil {
		return nil, fmt.Errorf("opcda: browse items: %w", firstErr)
	}
	return nodes, nil
}

type browsePositionClient interface {
	ChangeBrowsePosition(context.Context, *iopcbrowseserveraddressspace.ChangeBrowsePositionRequest, ...dcerpc.CallOption) (*iopcbrowseserveraddressspace.ChangeBrowsePositionResponse, error)
}

func resetOPCDABrowseToRoot(ctx context.Context, this *dcom.ORPCThis, browse browsePositionClient) error {
	for steps := 0; steps < 1024; steps++ {
		// OPC_BROWSE_UP fails once the cursor is at the address-space root.
		if _, err := browse.ChangeBrowsePosition(ctx, &iopcbrowseserveraddressspace.ChangeBrowsePositionRequest{
			This:            this,
			BrowseDirection: opcda.BrowseDirectionUp,
		}); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isOPCDABrowseRootBoundaryError(err) {
				return nil
			}
			return fmt.Errorf("opcda: reset browse position: %w", err)
		}
	}
	return fmt.Errorf("opcda: cannot return browse position to root")
}

func isOPCDABrowseRootBoundaryError(err error) bool {
	var hr *hresult.Error
	if !errors.As(err, &hr) {
		return false
	}
	// OPC DA servers report E_FAIL when OPC_BROWSE_UP is called at the root;
	// some implementations use E_INVALIDARG for the same boundary condition.
	return hr.Code == hresult.EFail.Code || hr.Code == hresult.EInvalidarg.Code
}

func (c *Client) enumBrowseStrings(ctx context.Context, ipid *dcom.IPID) ([]string, error) {
	es, err := ienumstring.NewEnumStringClient(ctx, c.conn, c.auth)
	if err != nil {
		return nil, err
	}
	es = es.IPID(ctx, ipid)
	const batch = 128
	var names []string
	for {
		next, err := es.Next(ctx, &ienumstring.NextRequest{This: c.this, Count: batch})
		if err != nil && !errors.Is(err, hresult.ErrorArithmeticOverflow) {
			return nil, err
		}
		if next == nil {
			break
		}
		names = append(names, next.Entries...)
		if next.Fetched < batch {
			break
		}
	}
	return names, nil
}
