package cluster

func (s *Service) CollaborationEnabled() bool { return s != nil && s.cfg.CollaborationEnabled }
