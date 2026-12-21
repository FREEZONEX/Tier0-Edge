package sourceresource

// S7Point names one memory area slice of a Siemens S7 controller.
type S7Point struct {
	ID       string `json:"id"`
	Area     string `json:"area"` // db | merker | input | output
	DBNumber int    `json:"dbNumber,omitempty"`
	Start    int    `json:"start"`
	Size     int    `json:"size"`
	DataType string `json:"dataType"` // bool | byte | int16 | uint16 | int32 | uint32 | float32 | float64 | string
	Writable bool   `json:"writable,omitempty"`
	Unit     string `json:"unit,omitempty"`
}

// S7Options is the connection and point set of an S7 controller.
type S7Options struct {
	Rack           int       `json:"rack"`
	Slot           int       `json:"slot"`
	PollIntervalMs int       `json:"pollIntervalMs,omitempty"`
	Points         []S7Point `json:"points,omitempty"`
}

func (p S7Point) NativeResource() NativeResource {
	models := []AccessModel{Publish, RequestReply}
	if p.Writable {
		models = append(models, Subscribe)
	}
	metadata := map[string]any{
		"area": p.Area, "start": p.Start, "size": p.Size,
		"dataType": p.DataType, "writable": p.Writable,
	}
	if p.Area == "db" {
		metadata["dbNumber"] = p.DBNumber
	}
	if p.Unit != "" {
		metadata["unit"] = p.Unit
	}
	return NativeResource{ID: "s7:" + p.ID, Name: p.ID, Models: models, Metadata: metadata}
}

// KNXPoint names one KNX group address.
type KNXPoint struct {
	ID           string `json:"id"`
	GroupAddress string `json:"groupAddress"` // main/middle/sub, e.g. 1/2/3
	DPT          string `json:"dpt"`          // main.sub, e.g. 1.001 or 9.001
	Writable     bool   `json:"writable,omitempty"`
	Unit         string `json:"unit,omitempty"`
}

// KNXOptions is the tunnel and point set of a KNXnet/IP gateway.
type KNXOptions struct {
	IndividualAddress string     `json:"individualAddress,omitempty"`
	PollIntervalMs    int        `json:"pollIntervalMs,omitempty"`
	Points            []KNXPoint `json:"points,omitempty"`
}

func (p KNXPoint) NativeResource() NativeResource {
	models := []AccessModel{Publish, RequestReply}
	if p.Writable {
		models = append(models, Subscribe)
	}
	metadata := map[string]any{
		"groupAddress": p.GroupAddress, "dpt": p.DPT, "writable": p.Writable,
	}
	if p.Unit != "" {
		metadata["unit"] = p.Unit
	}
	return NativeResource{ID: "knx:" + p.ID, Name: p.ID, Models: models, Metadata: metadata}
}

// BACnetPoint names one BACnet object property.
type BACnetPoint struct {
	ID         string `json:"id"`
	ObjectType uint16 `json:"objectType"`
	Instance   uint32 `json:"instance"`
	Property   uint8  `json:"property"` // 85 is present-value
	Writable   bool   `json:"writable,omitempty"`
	Unit       string `json:"unit,omitempty"`
}

// BACnetOptions is the device and point set of a BACnet/IP controller.
type BACnetOptions struct {
	DeviceInstance uint32        `json:"deviceInstance,omitempty"`
	PollIntervalMs int           `json:"pollIntervalMs,omitempty"`
	Points         []BACnetPoint `json:"points,omitempty"`
}

func (p BACnetPoint) NativeResource() NativeResource {
	models := []AccessModel{Publish, RequestReply}
	if p.Writable {
		models = append(models, Subscribe)
	}
	metadata := map[string]any{
		"objectType": p.ObjectType, "instance": p.Instance,
		"property": p.Property, "writable": p.Writable,
	}
	if p.Unit != "" {
		metadata["unit"] = p.Unit
	}
	return NativeResource{ID: "bacnet:" + p.ID, Name: p.ID, Models: models, Metadata: metadata}
}
