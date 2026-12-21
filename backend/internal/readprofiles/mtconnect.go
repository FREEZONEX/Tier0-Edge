package readprofiles

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Sequences and instance IDs are strings on the Stream boundary. An Agent can
// exceed JavaScript's safe integer range without losing checkpoint precision.
type MTCursor struct {
	InstanceID   string `json:"instanceId"`
	NextSequence string `json:"nextSequence"`
}
type mtElement struct {
	Kind       string            `json:"kind"`
	Attributes map[string]string `json:"attributes,omitempty"`
	Text       string            `json:"text,omitempty"`
	Children   []*mtElement      `json:"children,omitempty"`
}

func parseMTElement(d *xml.Decoder, start xml.StartElement, depth int, budget *int) (*mtElement, error) {
	*budget--
	if depth > 64 || *budget < 0 {
		return nil, errors.New("MTConnect XML node or depth limit exceeded")
	}
	element := &mtElement{Kind: start.Name.Local, Attributes: map[string]string{}}
	for _, a := range start.Attr {
		if a.Name.Space == "xmlns" || a.Name.Local == "xmlns" {
			continue
		}
		k := a.Name.Local
		if a.Name.Space != "" {
			k = "{" + a.Name.Space + "}" + k
		}
		if _, ok := element.Attributes[k]; ok {
			return nil, fmt.Errorf("duplicate XML attribute %s", k)
		}
		element.Attributes[k] = a.Value
	}
	var text strings.Builder
	for {
		tok, e := d.Token()
		if e != nil {
			return nil, e
		}
		switch t := tok.(type) {
		case xml.EndElement:
			element.Text = strings.TrimSpace(text.String())
			return element, nil
		case xml.StartElement:
			child, e := parseMTElement(d, t, depth+1, budget)
			if e != nil {
				return nil, e
			}
			element.Children = append(element.Children, child)
		case xml.CharData:
			text.Write(t)
		case xml.Directive:
			return nil, errors.New("MTConnect XML directive is unsupported")
		}
	}
}
func unsigned64(s string) (uint64, bool) {
	n, e := strconv.ParseUint(s, 10, 64)
	return n, e == nil && strconv.FormatUint(n, 10) == s
}

// MTDocument reads finite XML responses, including structured observations and
// Condition state attributes. No taxonomy is guessed from element text.
func MTDocument(raw []byte) (map[string]any, error) {
	if len(raw) == 0 || len(raw) > 4<<20 {
		return nil, errors.New("invalid MTConnect response size")
	}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var root *mtElement
	budget := 65536
	for {
		tok, e := dec.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if root != nil {
				return nil, errors.New("multiple MTConnect roots")
			}
			if t.Name.Local != "MTConnectDevices" && t.Name.Local != "MTConnectStreams" && t.Name.Local != "MTConnectError" {
				return nil, errors.New("unexpected MTConnect document")
			}
			if t.Name.Space != "" && !strings.HasPrefix(t.Name.Space, "urn:mtconnect.org:"+t.Name.Local+":") {
				return nil, errors.New("invalid MTConnect namespace")
			}
			root, e = parseMTElement(dec, t, 0, &budget)
			if e != nil {
				return nil, e
			}
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return nil, errors.New("text outside MTConnect document")
			}
		case xml.Directive:
			return nil, errors.New("unexpected XML directive")
		}
	}
	if root == nil {
		return nil, errors.New("missing MTConnect root")
	}
	out := map[string]any{"document": root.Kind}
	var header map[string]string
	var data *mtElement
	for _, c := range root.Children {
		switch c.Kind {
		case "Header":
			if header != nil {
				return nil, errors.New("duplicate MTConnect header")
			}
			header = c.Attributes
		case "Devices", "Streams", "Errors":
			if data != nil {
				return nil, errors.New("ambiguous MTConnect body")
			}
			data = c
		}
	}
	if header == nil || data == nil {
		return nil, errors.New("incomplete MTConnect document")
	}
	if _, ok := unsigned64(header["instanceId"]); !ok {
		return nil, errors.New("invalid MTConnect instanceId")
	}
	out["header"] = header
	switch root.Kind {
	case "MTConnectError":
		if data.Kind != "Errors" || len(data.Children) == 0 {
			return nil, errors.New("empty MTConnect error")
		}
		return nil, fmt.Errorf("MTConnect %s: %s", data.Children[0].Attributes["errorCode"], data.Children[0].Text)
	case "MTConnectDevices":
		if data.Kind != "Devices" {
			return nil, errors.New("missing device catalog")
		}
		out["devices"] = data.Children
	case "MTConnectStreams":
		if data.Kind != "Streams" {
			return nil, errors.New("missing streams")
		}
		first, ok1 := unsigned64(header["firstSequence"])
		next, ok2 := unsigned64(header["nextSequence"])
		last, ok3 := unsigned64(header["lastSequence"])
		if !ok1 || !ok2 || !ok3 || next < first || next > last && next-last != 1 {
			return nil, errors.New("inconsistent MTConnect buffer header")
		}
		var rows = []map[string]any{}
		for _, device := range data.Children {
			if device.Kind != "DeviceStream" {
				continue
			}
			for _, component := range device.Children {
				if component.Kind != "ComponentStream" {
					continue
				}
				for _, category := range component.Children {
					if category.Kind != "Samples" && category.Kind != "Events" && category.Kind != "Condition" {
						continue
					}
					for _, obs := range category.Children {
						if _, ok := unsigned64(obs.Attributes["sequence"]); !ok || obs.Attributes["dataItemId"] == "" {
							return nil, errors.New("invalid MTConnect observation identity")
						}
						rows = append(rows, map[string]any{"deviceUuid": device.Attributes["uuid"], "componentId": component.Attributes["componentId"], "category": category.Kind, "observation": obs})
					}
				}
			}
		}
		out["observations"] = rows
		out["cursor"] = MTCursor{header["instanceId"], header["nextSequence"]}
	}
	return out, nil
}
func (c MTCursor) Validate() error {
	_, id := unsigned64(c.InstanceID)
	_, seq := unsigned64(c.NextSequence)
	if !id || !seq {
		return errors.New("invalid MTConnect cursor")
	}
	return nil
}
func (c MTCursor) CheckHeader(instance, first, next string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	start, _ := unsigned64(c.NextSequence)
	oldest, ok := unsigned64(first)
	after, ok2 := unsigned64(next)
	if instance != c.InstanceID || !ok || !ok2 || start < oldest || after < start {
		return errors.New("MTConnect resume cursor is outside the current Agent buffer")
	}
	return nil
}
