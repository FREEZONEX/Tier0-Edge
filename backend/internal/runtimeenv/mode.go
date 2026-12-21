// Package runtimeenv describes how this Enterprise installation is hosted.
package runtimeenv

import (
	"os"
	"strings"
)

const Native = "native"
const Docker = "docker"
const K3s = "k3s"

// BuildDeployment is set for release artifacts. Runtime env is only a development fallback.
var BuildDeployment string

// BuildNativeSiteProfile records the native package's distribution site.
var BuildNativeSiteProfile string

// Mode derives deployment from the compiled artifact. Existing development
// launchers can select Native when there is no compiled deployment.
func Mode() string {
	if BuildDeployment != "" {
		switch BuildDeployment {
		case Native, K3s:
			return BuildDeployment
		default:
			return Docker
		}
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("TIER0_RUNTIME_MODE")), Native) {
		return Native
	}
	return Docker
}

func IsNative() bool { return Mode() == Native }
func IsK3s() bool    { return Mode() == K3s }
