package wire

// SerialSettings are accepted only on a locally attached, allowlisted port.
type SerialSettings struct {
	BaudRate int    `json:"baudRate,omitempty"`
	Parity   string `json:"parity,omitempty"`
	StopBits int    `json:"stopBits,omitempty"`
	DataBits int    `json:"dataBits,omitempty"`
}
