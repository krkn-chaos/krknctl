package utils

import (
	"runtime"

	"github.com/containers/podman/v5/pkg/machine/applehv"
	"github.com/containers/podman/v5/pkg/machine/libkrun"
	"github.com/containers/podman/v5/pkg/machine/vmconfigs"
)

// podmanMachineProviders returns the Podman machine providers of macOS, as
// Podman's provider.GetAll does there. It is a variable so tests can replace
// it.
var podmanMachineProviders = func() []vmconfigs.VMProvider {
	providers := []vmconfigs.VMProvider{new(applehv.AppleHVStubber)}
	if runtime.GOARCH == "arm64" {
		providers = append(providers, new(libkrun.LibKrunStubber))
	}
	return providers
}
