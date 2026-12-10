//go:build !darwin

package utils

import "github.com/containers/podman/v5/pkg/machine/vmconfigs"

// podmanMachineProviders returns no providers: krknctl looks for a Podman
// machine only on macOS. It is a variable so tests can replace it.
var podmanMachineProviders = func() []vmconfigs.VMProvider { return nil }
