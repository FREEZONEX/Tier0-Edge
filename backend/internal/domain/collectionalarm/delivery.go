package collectionalarm

// RequiresDataQualitySupport identifies events introduced by the Stream
// stale, flat signal, and frequency rules.
func (e Event) RequiresDataQualitySupport() bool {
	return isDataQuality(e.Rule.Kind)
}

// PendingForLegacyCenter lets an older Center keep receiving existing alarm
// kinds while newer events wait in the same durable buffer for an upgrade.
func (s *Service) PendingForLegacyCenter(target string, limit int) []Event {
	if limit <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	events := make([]Event, 0, min(limit, len(s.durable.Pending)))
	for _, event := range s.durable.Pending {
		if event.Target != target || event.RequiresDataQualitySupport() {
			continue
		}
		events = append(events, copyEvent(event))
		if len(events) == limit {
			break
		}
	}
	return events
}
