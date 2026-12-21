package opcuaruntime

import (
	"context"
	"slices"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
	"github.com/gopcua/opcua/ua"
)

const selectionBatchSize = 512

// Folder references already carry the display name and node class. Only a
// Variable's session-specific read permission requires an attribute read.
func discoverSelection(ctx context.Context, s session, parent string, configured []string) ([]sourcestream.NativeResource, error) {
	namespaces, err := s.NamespaceArray(ctx)
	if err != nil {
		return nil, err
	}
	items := []sourcestream.NativeResource{}
	size := len("{\"data\":[]}\n")
	appendPage := func(refs []*ua.ReferenceDescription) error {
		for batch := range slices.Chunk(refs, selectionBatchSize) {
			if err := ctx.Err(); err != nil {
				return err
			}
			var attrs []*ua.ReadValueID
			for _, ref := range batch {
				node := referenceNodeID(ref)
				if len(configured) > 0 {
					attrs = append(attrs, &ua.ReadValueID{NodeID: node, AttributeID: ua.AttributeIDDisplayName}, &ua.ReadValueID{NodeID: node, AttributeID: ua.AttributeIDNodeClass})
				}
				if len(configured) > 0 || ref.NodeClass == ua.NodeClassVariable {
					attrs = append(attrs, &ua.ReadValueID{NodeID: node, AttributeID: ua.AttributeIDUserAccessLevel})
				}
			}
			var values []*ua.DataValue
			if len(attrs) > 0 {
				values, err = s.Read(ctx, attrs...)
				if err != nil {
					return err
				}
				if len(values) != len(attrs) || slices.Contains(values, nil) {
					return fail(codeProtocolFailed)
				}
			}
			for _, ref := range batch {
				node := referenceNodeID(ref)
				name := nodeIDString(node)
				class := ref.NodeClass
				if ref.DisplayName != nil && ref.DisplayName.Text != "" {
					name = ref.DisplayName.Text
				}
				if len(configured) > 0 {
					for _, v := range values[:2] {
						if err := statusFailure(v.Status); err != nil {
							return err
						}
					}
					label, ok := displayNameOf(values[0])
					if !ok {
						return fail(codeProtocolFailed)
					}
					if label != "" {
						name = label
					}
					n, ok := numericOf(values[1])
					if !ok {
						return fail(codeProtocolFailed)
					}
					class = ua.NodeClass(n)
					values = values[2:]
				}
				models := []sourcestream.AccessModel{}
				if len(configured) > 0 || class == ua.NodeClassVariable {
					access := values[0]
					values = values[1:]
					level, ok := numericOf(access)
					if class == ua.NodeClassVariable && access.Status == ua.StatusOK && ok && level&1 != 0 {
						models = append(models, sourcestream.Publish)
					}
				}
				var uri any
				if i := int(node.Namespace()); i < len(namespaces) && namespaces[i] != "" {
					uri = namespaces[i]
				}
				item := sourcestream.NativeResource{ID: "opcua:" + nodeIDString(node), Name: name, Models: models, Metadata: map[string]any{"selectionOnly": true, "nodeId": nodeIDString(node), "nodeClass": int32(class), "namespaceUri": uri, "browsable": class == ua.NodeClassObject}}
				size += len(mustJSON(item))
				if len(items) > 0 {
					size++
				}
				if size > streamexec.MaxExchangeBytes {
					return fail(codeFolderPreviewLimit)
				}
				items = append(items, item)
			}
		}
		return nil
	}
	if len(configured) > 0 {
		refs := make([]*ua.ReferenceDescription, 0, len(configured))
		for _, raw := range configured {
			node, err := parseNodeID(raw)
			if err != nil {
				return nil, failWith(codeProtocolFailed, err)
			}
			refs = append(refs, &ua.ReferenceDescription{NodeID: &ua.ExpandedNodeID{NodeID: node}})
		}
		err = appendPage(refs)
	} else {
		raw := trimResourcePrefix(parent)
		if raw == "" {
			raw = "i=85"
		}
		node, e := parseNodeID(raw)
		if e != nil {
			return nil, failWith(codeProtocolFailed, e)
		}
		err = browseChildPages(ctx, s, node, appendPage)
	}
	if err != nil {
		return nil, err
	}
	return items, nil
}
