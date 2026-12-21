package unsv2

import (
	"strconv"
	"strings"
)

type pipelineGroupOrder struct {
	first, last bool
}

func (o *pipelineGroupOrder) accumulator(op, column string) string {
	name := strings.TrimPrefix(op, "$")
	if name == "first" {
		o.first = true
	} else {
		o.last = true
	}
	// Keep only the chosen value so the aggregate does not retain an entire group.
	return "(jsonb_agg(g." + column + ") FILTER (WHERE g.group_" + name + "_rank=1))->0"
}

func (o *pipelineGroupOrder) inputSQL(inputs []string, from string, sourceOrder []string) string {
	if !o.first && !o.last {
		return "SELECT " + strings.Join(inputs, ",") + from
	}
	order := make([]string, 0, len(sourceOrder))
	for i, column := range sourceOrder {
		alias := "source_order_" + strconv.Itoa(i)
		inputs = append(inputs, column+" AS "+alias)
		order = append(order, "s."+alias)
	}
	base := "SELECT " + strings.Join(inputs, ",") + from
	selects := append([]string{"s.*"}, o.rankColumns("s.group_key", order...)...)
	return "SELECT " + strings.Join(selects, ",") + " FROM (" + base + ") s"
}

func (o *pipelineGroupOrder) rankColumns(partition string, order ...string) []string {
	var selects []string
	window := "row_number() OVER (PARTITION BY " + partition + " ORDER BY "
	if o.first {
		selects = append(selects, window+strings.Join(order, ",")+") AS group_first_rank")
	}
	if o.last {
		selects = append(selects, window+strings.Join(order, " DESC,")+" DESC) AS group_last_rank")
	}
	return selects
}
