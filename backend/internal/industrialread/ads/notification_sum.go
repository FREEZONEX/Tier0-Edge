package ads

import (
	"encoding/binary"
	"fmt"
)

// SumUp support is negotiated separately per command on each connection.
// Never replay a request after a timeout, ambiguous result or malformed reply.
func unsupportedSum(err error) bool {
	switch err {
	case resultError(0x701), resultError(0x702), resultError(8), resultError(11), amsError(8), amsError(11):
		return true
	}
	return false
}

func (s *Session) notificationSum(group uint32, n, width int, body []byte) ([]byte, error) {
	size := width * n
	header := words(group, uint32(n), uint32(size), uint32(len(body)))
	return s.request(9, append(header, body...), size)
}

func (w *Subscription) register() error {
	var batch []registration
	for _, p := range w.points {
		if _, ok := w.active[p.ID]; ok {
			continue
		}
		group, offset, bad := w.s.location(p)
		if bad != "" {
			w.enqueue(p.ID, bad, 0)
			continue
		}
		batch = append(batch, registration{w, p, group, offset})
	}
	for len(batch) > 0 {
		n := min(chunkSize, len(batch))
		if err := w.addBatch(batch[:n]); err != nil {
			return err
		}
		batch = batch[n:]
	}
	return nil
}

func (w *Subscription) addBatch(batch []registration) error {
	s := w.s
	if len(batch) > 1 && s.singleAdd {
		for _, r := range batch {
			if err := w.addBatch([]registration{r}); err != nil {
				return err
			}
		}
		return nil
	}
	// ADSTRANS_SERVERONCHA, no batching delay, cycle in 100 ns ticks.
	req := make([]byte, 0, 40*len(batch))
	for _, r := range batch {
		req = append(req, words(r.group, r.offset, uint32(r.point.Count), 4, 0, w.ticks, 0, 0, 0, 0)...)
	}
	var data []byte
	var err error
	s.adding = true
	if len(batch) == 1 {
		data, err = s.request(6, req, 4)
		if code, ok := err.(resultError); ok {
			data, err = words(uint32(code), 0), nil
		} else if err == nil {
			data = append(words(0), data...)
		}
	} else {
		data, err = s.notificationSum(0xf085, len(batch), 8, req)
	}
	s.adding = false
	early := s.early
	s.early = nil
	if err != nil {
		if len(batch) > 1 && unsupportedSum(err) && len(early) == 0 {
			s.singleAdd = true
			return w.addBatch(batch)
		}
		return err
	}
	if s.notifications == nil {
		s.notifications = make(map[uint32]registration)
	}
	le := binary.LittleEndian
	for _, r := range batch {
		code, h := le.Uint32(data), le.Uint32(data[4:])
		data = data[8:]
		if code != 0 {
			if h != 0 {
				return fmt.Errorf("ADS rejected notification with handle")
			}
			if code == 0x710 || code == 0x711 {
				s.invalidate(r.point, r.offset)
			}
			w.enqueue(r.point.ID, rejected(code), 0)
			continue
		}
		if _, exists := s.notifications[h]; exists || h == 0 {
			return fmt.Errorf("invalid ADS notification handle")
		}
		w.active[r.point.ID] = h
		s.notifications[h] = r
	}
	// Bind the whole response before replaying first samples in wire order.
	for _, v := range early {
		if r, ok := s.notifications[v.handle]; ok && r.watch == w {
			r.deliver(v.data, v.at)
		}
	}
	return nil
}

func (s *Session) unsubscribe(w *Subscription) error {
	var handles []uint32
	for handle, r := range s.notifications {
		if w != nil && r.watch != w {
			continue
		}
		delete(s.notifications, handle)
		delete(r.watch.active, r.point.ID)
		r.watch.resetPending()
		handles = append(handles, handle)
	}
	for len(handles) > 0 {
		n := min(len(handles), chunkSize)
		if n > 1 && !s.singleDelete {
			data, err := s.notificationSum(0xf086, n, 4, words(handles[:n]...))
			if unsupportedSum(err) {
				s.singleDelete = true
				continue
			}
			if err != nil {
				return err
			}
			for len(data) > 0 {
				if code := binary.LittleEndian.Uint32(data); code != 0 && code != 0x714 {
					return resultError(code)
				}
				data = data[4:]
			}
		} else {
			n = 1
			_, err := s.request(7, words(handles[0]), 0)
			if err != nil && err != resultError(0x714) {
				return err
			}
		}
		handles = handles[n:]
	}
	return nil
}
