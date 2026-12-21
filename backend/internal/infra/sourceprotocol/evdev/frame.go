package evdev

// US keyboard layout. The first key in each row is its Linux input keycode.
var scanRows = []struct {
	first          uint16
	plain, shifted string
}{
	{2, "1234567890-=", "!@#$%^&*()_+"},
	{16, "qwertyuiop[]", "QWERTYUIOP{}"},
	{30, "asdfghjkl;'\x60", "ASDFGHJKL:\"~"},
	{43, "\\zxcvbnm,./", "|ZXCVBNM<>?"},
	{55, "*", "*"}, {57, " ", " "}, {71, "789-456+1230.", "789-456+1230."}, {98, "/", "/"},
}

type scannerFrame struct {
	data                           []byte
	leftShift, rightShift, invalid bool
}

func (s *scannerFrame) key(code uint16, value uint32) string {
	switch code {
	case 42:
		s.leftShift = value != 0
		return ""
	case 54:
		s.rightShift = value != 0
		return ""
	}
	if value != 1 {
		return ""
	}
	if code == 28 || code == 96 {
		var line string
		if !s.invalid {
			line = string(s.data)
		}
		s.data = s.data[:0]
		s.invalid = false
		return line
	}
	if len(s.data) >= 4096 {
		s.invalid = true
	}
	if s.invalid {
		return ""
	}
	for _, r := range scanRows {
		i := int(code) - int(r.first)
		if i >= 0 && i < len(r.plain) {
			chars := r.plain
			if s.leftShift || s.rightShift {
				chars = r.shifted
			}
			s.data = append(s.data, chars[i])
			return ""
		}
	}
	s.invalid = true
	return ""
}
