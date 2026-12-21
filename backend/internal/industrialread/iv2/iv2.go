// Package iv2 implements read-only Keyence IV2 nonprocedural TCP commands.
package iv2

import (
	"bufio"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"backend/internal/industrialread/wire"
)

var pointAddress = regexp.MustCompile(`^(program|number|result|tool:(0[0-9]|1[0-6]):(status|raw))$`)

func Validate(p wire.ScalarPoint) error {
	if p.Count != 1 || p.DataType != "" || !pointAddress.MatchString(p.Address) {
		return fmt.Errorf("invalid IV2 field")
	}
	return nil
}

func decimal(s string, width, maximum int) (int, error) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || len(s) != width || n > uint64(maximum) {
		return 0, fmt.Errorf("invalid IV2 number")
	}
	return int(n), nil
}

// Only accept standard RT frames. Detailed reports have a different layout.
func result(fields []string) (map[string]any, error) {
	if len(fields) < 5 || len(fields) > 2+17*3 || (len(fields)-2)%3 != 0 || fields[1] != "OK" && fields[1] != "NG" {
		return nil, fmt.Errorf("invalid IV2 standard result")
	}
	n, err := decimal(fields[0], 5, 32767)
	if err != nil {
		return nil, err
	}
	values := map[string]any{"number": n, "result": fields[1]}
	for i := 2; i < len(fields); i += 3 {
		if _, err := decimal(fields[i], 2, 16); err != nil {
			return nil, err
		}
		prefix := "tool:" + fields[i] + ":"
		status := fields[i+1]
		if values[prefix+"status"] != nil || status != "OK" && status != "NG" && status != "--" {
			return nil, fmt.Errorf("invalid IV2 tool status")
		}
		v, err := decimal(fields[i+2], 7, 9999999)
		if err != nil {
			return nil, err
		}
		values[prefix+"status"] = status
		// The documented zero for an unavailable tool is not a measurement.
		if status != "--" {
			values[prefix+"raw"] = v
		}
	}
	return values, nil
}

func Read(ctx context.Context, addr string, points []wire.ScalarPoint) (map[string]any, error) {
	program, report := false, false
	for _, p := range points {
		if err := Validate(p); err != nil {
			return nil, err
		}
		if p.Address == "program" {
			program = true
		} else {
			report = true
		}
	}
	c, closeConn, err := wire.Open(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer closeConn()
	reader := bufio.NewReaderSize(c, 1024)
	query := func(command string) ([]string, error) {
		if err := wire.Write(c, []byte(command+"\r")); err != nil {
			return nil, err
		}
		line, err := reader.ReadSlice('\r')
		if err != nil {
			return nil, err
		}
		fields := strings.Split(string(line[:len(line)-1]), ",")
		for i := range fields {
			fields[i] = strings.Trim(fields[i], " ")
		}
		if fields[0] != command {
			return nil, fmt.Errorf("unexpected IV2 response for %s", command)
		}
		return fields[1:], nil
	}
	if len(points) == 0 {
		id, err := query("VI")
		if err != nil {
			return nil, err
		}
		if len(id) != 2 || !strings.HasPrefix(id[0], "IV2-") || id[1] == "" {
			return nil, fmt.Errorf("invalid IV2 identity")
		}
		return nil, nil
	}
	data := map[string]any{}
	if report {
		fields, err := query("RT")
		if err != nil {
			return nil, err
		}
		data, err = result(fields)
		if err != nil {
			return nil, err
		}
	}
	if program {
		fields, err := query("PR")
		if err != nil {
			return nil, err
		}
		if len(fields) != 1 {
			return nil, fmt.Errorf("invalid IV2 program response")
		}
		data["program"], err = decimal(fields[0], 3, 127)
		if err != nil {
			return nil, err
		}
	}
	values := make(map[string]any, len(points))
	for _, p := range points {
		v, ok := data[p.Address]
		if !ok {
			return nil, fmt.Errorf("IV2 field unavailable")
		}
		values["keyence-iv2:"+p.ID] = v
	}
	return values, nil
}
