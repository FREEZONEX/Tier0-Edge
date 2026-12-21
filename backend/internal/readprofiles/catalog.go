// Package readprofiles describes native resources shared by Cloud and Enterprise.
// Authentication, transport, egress policy and Stream checkpoints stay with each host.
package readprofiles

import (
	"errors"
	"net/url"
	"strings"
)

type Resource struct{ ID, Name, Path, Description string }
type Profile struct {
	ID, Name, Auth string
	Parameters     []string
	Probe          string
	ProbeQuery     map[string]string
	Resources      []Resource
}

// Catalog returns fresh values so schema builders cannot mutate another request's defaults.
func Catalog() []Profile {
	return withWriteParameters(append([]Profile{
		{"dynamics-365", "Dynamics 365 Dataverse", "bearer", nil, "accounts", map[string]string{"$top": "1", "$select": "accountid"}, []Resource{
			{"accounts", "客户", "api/data/v9.2/accounts", "主键 accountid。用 $filter 读取 modifiedon 时间窗，按 @odata.nextLink 续页。"},
			{"products", "产品", "api/data/v9.2/products", "主键 productid。支持 $select、$filter 和 @odata.nextLink。"}}},
		{"oracle-fusion", "Oracle Fusion Cloud SCM", "basic", nil, "items", map[string]string{"limit": "1"}, []Resource{
			{"items", "物料", "fscmRestApi/resources/11.13.18.05/itemsV2", "保留 ItemId 与 OrganizationId。使用 q、fields、limit、offset 读取。"},
			{"work-orders", "离散工单", "fscmRestApi/resources/11.13.18.05/workOrders", "主键 WorkOrderId。使用 q 过滤 LastUpdateDate，按 hasMore、offset 和 count 续页。"}}},
		{"netsuite", "Oracle NetSuite SuiteTalk", "bearer", nil, "inventory-items", map[string]string{"limit": "1"}, []Resource{
			{"inventory-items", "库存物料目录", "services/rest/record/v1/inventoryItem", "返回记录 id 和链接。使用 limit、offset、q 过滤与分页。"},
			{"inventory-item", "库存物料详情", "services/rest/record/v1/inventoryItem/{id}", "按 NetSuite 内部 id 读完整物料记录。"},
			{"work-orders", "生产工单目录", "services/rest/record/v1/workOrder", "返回工单内部 id。按 links[rel=next] 续页。"},
			{"work-order", "生产工单详情", "services/rest/record/v1/workOrder/{id}", "按内部 id 读取工单字段和子表链接。"}}},
		{"maintainx", "MaintainX", "bearer", nil, "assets", map[string]string{"limit": "1"}, []Resource{
			{"assets", "设备", "v1/assets", "主键 id。支持 updatedAt[gte] 和 cursor，续页时保留原过滤条件。"},
			{"work-orders", "维修工单", "v1/workorders", "主键 id。使用 updatedAt[gte] 和 cursor，保留供应商的完整工单。"}}},
		{"labvantage", "LabVantage LIMS", "basic", []string{"samplePath", "resultPath"}, "samples", nil, []Resource{
			{"samples", "样品", "@samplePath", "读取站点 RESTPolicy 开放的样品查询。路径由 Source 管理员配置，脚本只传查询参数。"},
			{"results", "检验结果", "@resultPath", "读取站点发布的检验结果。保留 SDC、记录键、方法版本、数据集和重复测量编号。"}}},
		{"aras-innovator", "Aras Innovator", "bearer", nil, "parts", map[string]string{"$top": "1"}, []Resource{
			{"parts", "零件", "Part", "服务根配置为 Innovator 的 server/odata/。主键 id，modified_on 用于增量读取。"},
			{"bom", "零件 BOM 关系", "Part%20BOM", "读取独立的关系 id、source_id、related_id 和数量，支持 OData 分页。"}}},
		{"mtconnect", "MTConnect Agent", "basic", nil, "probe", nil, []Resource{
			{"probe", "设备与数据项", "probe", "返回设备、组件、DataItem 定义。设备 uuid 和 DataItem id 共同标识数据项。"},
			{"current", "当前观测", "current", "读取当前样本、事件与条件，保留源时间、序号及 UNAVAILABLE。"},
			{"sample", "顺序样本", "sample", "使用 from 和 count。持久化 instanceId 与 nextSequence，检测 Agent 重启及缓冲区过期。"}}},
	}, append(dataCatalog(), businessCatalog()...)...))
}

var index = func() map[string]Profile {
	m := map[string]Profile{}
	for _, p := range Catalog() {
		m[p.ID] = p
	}
	return m
}()

func Lookup(id string) (Profile, bool) { p, ok := index[id]; return p, ok }

// BindPath resolves a site-owned relative path. It cannot select another host,
// escape the service root or provide request parameters on behalf of a Stream.
func BindPath(path string, parameters map[string]string) (string, error) {
	key, needsBinding := strings.CutPrefix(path, "@")
	if !needsBinding {
		return path, nil
	}
	path = parameters[key]
	if path == "" || len(path) > 512 || strings.HasPrefix(path, "/") || strings.ContainsAny(path, "%\\?#{}\r\n\t") {
		return "", errors.New("invalid site resource path")
	}
	first, _, _ := strings.Cut(path, "/")
	if strings.Contains(first, ":") {
		return "", errors.New("invalid site resource root")
	}
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." || strings.TrimSpace(part) != part || strings.IndexFunc(part, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return "", errors.New("invalid site resource path component")
		}
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/"), nil
}
