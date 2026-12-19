//go:build (darwin || linux) && (amd64 || arm64)

package models

import (
	"errors"
	"fmt"

	"github.com/ebitengine/purego"
)

// ortAPIBase mirrors the C OrtApiBase struct.
type ortAPIBase struct {
	getAPI           uintptr // const OrtApi* (*)(uint32_t version)
	getVersionString uintptr // const char* (*)(void)
}

// CheckORT loads the ONNX Runtime library at path and checks that it
// supports C API version api. It returns the library's version string.
func CheckORT(path string, api uint32) (string, error) {
	lib, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return "", err
	}
	defer func() { _ = purego.Dlclose(lib) }()
	var apiBase func() *ortAPIBase
	sym, err := purego.Dlsym(lib, "OrtGetApiBase")
	if err != nil {
		return "", fmt.Errorf("not an ONNX Runtime library: %w", err)
	}
	purego.RegisterFunc(&apiBase, sym)
	base := apiBase()
	if base == nil || base.getAPI == 0 || base.getVersionString == 0 {
		return "", errors.New("OrtGetApiBase returned no API")
	}
	var (
		getAPI     func(uint32) uintptr
		getVersion func() string
	)
	purego.RegisterFunc(&getAPI, base.getAPI)
	purego.RegisterFunc(&getVersion, base.getVersionString)
	v := getVersion()
	if getAPI(api) == 0 {
		return v, fmt.Errorf("version %s does not support ORT API version %d", v, api)
	}
	return v, nil
}
