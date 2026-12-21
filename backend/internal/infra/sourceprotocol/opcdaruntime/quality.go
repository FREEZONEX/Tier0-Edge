// Package opcdaruntime implements the OPC Classic Data Access client runtime.
package opcdaruntime

import "time"

// Quality is the major quality class encoded in the upper two bits of the
// low byte of an OPC DA quality word. The complete word must also be retained
// because it contains substatus, limit and vendor-specific information.
type Quality string

const (
	QualityBad       Quality = "bad"
	QualityUncertain Quality = "uncertain"
	QualityGood      Quality = "good"
	QualityUnknown   Quality = "unknown"
)

// ClassifyQuality maps the OPC DA quality class without discarding the raw
// quality word. The reserved class is not treated as good.
func ClassifyQuality(raw uint16) Quality {
	switch raw & 0xc0 {
	case 0x00:
		return QualityBad
	case 0x40:
		return QualityUncertain
	case 0xc0:
		return QualityGood
	default:
		return QualityUnknown
	}
}

// Reading preserves the per-item HRESULT and the timestamp supplied by the
// server. A zero timestamp means the server did not supply a usable timestamp;
// it must not be silently replaced with the platform's receive time.
type Reading struct {
	ItemID          string    `json:"itemId"`
	Value           any       `json:"value"`
	QualityWord     uint16    `json:"qualityWord"`
	Quality         Quality   `json:"quality"`
	SourceTimestamp time.Time `json:"sourceTimestamp"`
	HRESULT         int32     `json:"hresult"`
}

// NewReading creates a reading without interpreting a failed item as good,
// even if the server returned a stale good quality word alongside the error.
func NewReading(itemID string, value any, quality uint16, sourceTimestamp time.Time, hresult int32) Reading {
	class := ClassifyQuality(quality)
	if hresult < 0 {
		class = QualityBad
	}
	return Reading{
		ItemID: itemID, Value: value, QualityWord: quality, Quality: class,
		SourceTimestamp: sourceTimestamp, HRESULT: hresult,
	}
}
