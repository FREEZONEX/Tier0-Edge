package sourcestream

// CenterEdgeSource is an internal reference, never a device connection.
const CenterEdgeSource Protocol = "edge"

func (p ExecutionPlan) IsCenterSource() bool {
	return p.programSourceBinding().Target != nil
}
