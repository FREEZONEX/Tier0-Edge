package profi

// dpInput consumes a raw 8E1 monitor stream, which can start mid-telegram.
// Skip complete unrelated frames, including requests, token and SAP traffic.
// SD2 and SD3 lengths count DA, SA, FC and data but not FCS or ED.
func (m *Monitor) dpInput(buf []byte) (data, rest []byte, err error) {
	for len(buf) > 0 {
		header, length := 1, 0
		switch buf[0] {
		case 0x68:
			if len(buf) < 4 {
				return nil, buf, nil
			}
			if buf[1] < 4 || buf[1] > 249 || buf[1] != buf[2] || buf[3] != 0x68 {
				buf = buf[1:]
				continue
			}
			header, length = 4, int(buf[1])
		case 0xa2:
			length = 11
		case 0x10:
			length = 3
		case 0xdc:
			if len(buf) < 3 {
				return nil, buf, nil
			}
			buf = buf[3:]
			continue
		default:
			buf = buf[1:]
			continue
		}
		end := header + length
		if len(buf) < end+2 {
			return nil, buf, nil
		}
		body := buf[header:end]
		var sum byte
		for _, v := range body {
			sum += v
		}
		if buf[end+1] != 0x16 || buf[end] != sum {
			buf = buf[1:]
			continue
		}
		buf = buf[end+2:]
		// Exact station bytes exclude frames with SAP extensions. Only normal
		// low-priority Data_Exchange responses carry the supported input image.
		if body[0] != m.master || body[1] != m.slave || length == 3 {
			continue
		}
		if body[2] != 0x08 || length != 3+m.inputBytes {
			return nil, nil, ErrQuality
		}
		return body[3:], buf, nil
	}
	return nil, buf, nil
}
