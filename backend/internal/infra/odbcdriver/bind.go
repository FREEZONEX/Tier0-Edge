//go:build (windows || (linux && !android)) && (amd64 || arm64)

package odbcdriver

import (
	"reflect"

	"github.com/ebitengine/purego"
)

func bindManager(symbol func(string) (uintptr, error)) (*manager, error) {
	var m manager
	value := reflect.ValueOf(&m).Elem()
	for i := 0; i < value.NumField(); i++ {
		addr, err := symbol(value.Type().Field(i).Name)
		if err != nil || addr == 0 {
			return nil, ErrUnavailable
		}
		purego.RegisterFunc(value.Field(i).Addr().Interface(), addr)
	}
	return &m, nil
}
