// Package iolink reads the JSON for IO-Link v1 master1portN profile.
package iolink

import (
	"context"

	"encoding/json"
	"fmt"
	"io"

	"net"
	"net/http"

	"strconv"
	"strings"

	"backend/internal/industrialread/wire"
)

type field struct {
	port int
	wire.InputField
}

func parse(p wire.ScalarPoint) (field, error) {
	parts := strings.Split(p.Address, ":")
	if len(parts) != 3 || p.Count != 1 || p.DataType != "" {
		return field{}, fmt.Errorf("invalid IO-Link field")
	}
	port, err := strconv.Atoi(parts[0])
	if err != nil || port < 1 || port > 255 || strconv.Itoa(port) != parts[0] {
		return field{}, fmt.Errorf("invalid IO-Link port")
	}
	input, err := wire.ParseInputField(parts[1], parts[2], 32)
	return field{port, input}, err
}

func Validate(p wire.ScalarPoint) error { _, err := parse(p); return err }

// Read uses a single GET per port per poll. Keep the configured hostname for
// TLS and Host, but connect only to the address resolved by source-runtime.
func Read(ctx context.Context, endpoint, pinned string, points []wire.ScalarPoint) (map[string]any, error) {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", pinned)
		},
		MaxResponseHeaderBytes: 16384, DisableCompression: true,
	}
	defer tr.CloseIdleConnections()
	get := func(path string, dst any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/iolink/v1/"+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		// RoundTrip cannot follow redirects or inherit proxy settings.
		resp, err := tr.RoundTrip(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("IO-Link master HTTP status %d", resp.StatusCode)
		}
		const limit = 16384
		raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil || len(raw) > limit || json.Unmarshal(raw, dst) != nil {
			return fmt.Errorf("invalid IO-Link response")
		}
		return nil
	}
	if len(points) == 0 {
		var id struct {
			VendorName, ProductName string
			VendorID                int
		}
		if err := get("masters/1/identification", &id); err != nil {
			return nil, err
		}
		if id.VendorID <= 0 && id.VendorName == "" && id.ProductName == "" {
			return nil, fmt.Errorf("missing IO-Link master identity")
		}
		return nil, nil
	}
	ports := map[int][]byte{}
	values := make(map[string]any, len(points))
	for _, p := range points {
		f, err := parse(p)
		if err != nil {
			return nil, err
		}
		data, ok := ports[f.port]
		if !ok {
			var result struct {
				GetData struct {
					IOLink struct {
						Valid bool
						Value []*uint8
					}
				}
			}
			if err = get(fmt.Sprintf("devices/master1port%d/processdata/value", f.port), &result); err != nil {
				return nil, err
			}
			input := result.GetData.IOLink
			if !input.Valid || len(input.Value) == 0 || len(input.Value) > 32 {
				return nil, fmt.Errorf("invalid IO-Link process input")
			}
			for _, v := range input.Value {
				if v == nil {
					return nil, fmt.Errorf("invalid IO-Link byte")
				}
				data = append(data, *v)
			}
			ports[f.port] = data
		}
		value, err := f.Decode(data)
		if err != nil {
			return nil, err
		}
		values["io-link:"+p.ID] = value
	}
	return values, nil
}
