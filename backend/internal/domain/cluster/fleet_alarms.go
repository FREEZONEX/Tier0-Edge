package cluster

import (
	"context"
	"encoding/json"
	"slices"

	"backend/internal/domain/collectionalarm"

	"github.com/google/uuid"
)

func alarmIngressGrant(nodeID, installationID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("collection-alarm/"+nodeID+"/"+installationID)).String()
}

func AlarmDeliveryTarget(centerID, nodeID string) string {
	return centerID + ":" + nodeID
}

func (s *Service) CollectionAlarmTarget() (string, error) {
	connection, err := s.storageConnection()
	if err != nil {
		return "", err
	}
	return AlarmDeliveryTarget(connection.CenterID, connection.NodeID), nil
}

func (s *Service) SendCollectionAlarmEvents(ctx context.Context, target string, events []collectionalarm.Event) ([]string, error) {
	connection, err := s.storageConnection()
	if err != nil {
		return nil, err
	}
	if target != AlarmDeliveryTarget(connection.CenterID, connection.NodeID) {
		return nil, ErrFleetInstallationChanged
	}
	raw, err := s.callStorageConnection(ctx, connection, "alarms.ingest", "node", struct {
		Events []collectionalarm.Event `json:"events"`
	}{Events: events})
	if err != nil {
		return nil, err
	}
	var result struct {
		Accepted []string `json:"accepted"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	for _, id := range result.Accepted {
		if !slices.ContainsFunc(events, func(event collectionalarm.Event) bool { return event.ID == id }) {
			return nil, ErrInvalid
		}
	}
	return result.Accepted, nil
}
