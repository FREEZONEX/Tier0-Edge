package cluster

import (
	"context"
	"errors"
	"fmt"
)

func (s *Service) stopChildConnectionsForHost(ctx context.Context) error {
	if s.localAgent != nil {
		if _, err := s.localAgent.DisconnectConnection(ctx); err != nil {
			return errors.Join(fmt.Errorf("disconnect local Fleet Agent: %w", err))
		}
	}
	return nil
}
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.storageMu.Lock()
		s.storageClosed = true
		cancel := s.storageCancel
		worker := s.storageWorker
		s.storageCancel = nil
		s.storageWorker = nil
		s.storageMu.Unlock()

		if cancel != nil {
			cancel()
		}
		if s.closed != nil {
			close(s.closed)
		}
		enterpriseFleet.stopData(s)
		if worker != nil {
			worker.Stop()
		}
		s.management.hub.Close()
		s.storageWg.Wait()
		enterpriseFleet.closeIdleData(s)
		s.overlay.close()
	})
	if s.fleet != nil {
		s.fleet.closeAll()
	}
}

func (s *Service) localMqttBrokers() string { return s.ingestCfg.MqttBrokers }
