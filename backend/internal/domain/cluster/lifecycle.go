package cluster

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
		s.storageWg.Wait()
		enterpriseFleet.closeIdleData(s)
		s.overlay.close()
	})
}

func (s *Service) localMqttBrokers() string { return s.ingestCfg.MqttBrokers }
