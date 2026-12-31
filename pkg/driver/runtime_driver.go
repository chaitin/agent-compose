package driver

import (
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"strings"
)

const (
	RuntimeDriverBoxlite      = appconfig.RuntimeDriverBoxlite
	RuntimeDriverDocker       = appconfig.RuntimeDriverDocker
	RuntimeDriverMicrosandbox = appconfig.RuntimeDriverMicrosandbox
	RuntimeDriverK8s          = appconfig.RuntimeDriverK8s
)

func resolveRuntimeDriver(value string) string {
	return appconfig.ResolveRuntimeDriver(value)
}

func ResolveRuntimeDriver(value string) string {
	return resolveRuntimeDriver(value)
}

func validateRuntimeDriver(value string) error {
	return appconfig.ValidateRuntimeDriver(value)
}

func ValidateRuntimeDriver(value string) error {
	return validateRuntimeDriver(value)
}

// RuntimeDriverSupportsStoppedRuntimeRetention reports whether a driver can
// stop a sandbox while preserving the same private writable runtime for a
// later resume. Kubernetes Pods have no stopped-but-retained lifecycle state:
// stopping a Pod deletes it, and resume creates a new Pod from the image.
func RuntimeDriverSupportsStoppedRuntimeRetention(driver string) bool {
	return resolveRuntimeDriver(driver) != RuntimeDriverK8s
}

// RuntimeDriverSharesHostFilesystem reports whether a driver makes the
// sandbox's workspace and home visible to the daemon through a shared mount.
// The k8s Pod has no shared filesystem: guest files and directories reach it
// only through the GuestFileWriter/GuestDirWriter capabilities, so a k8s
// runtime that does not expose them cannot transfer data at all.
func RuntimeDriverSharesHostFilesystem(driver string) bool {
	return resolveRuntimeDriver(driver) != RuntimeDriverK8s
}

// RuntimeRefPrefix returns the prefix sandboxstore uses to precompute a new
// sandbox's RuntimeRef (and, for every driver, the resulting container/Pod
// name each driver's own naming fallback would otherwise compute) before the
// driver itself has run. The k8s driver's Pod name is deliberately prefixed
// "agent-compose-sandbox-" rather than bare "agent-compose-" so it reads
// distinctly from the daemon's own Deployment-managed Pod name in a plain
// `kubectl get pods` (see k8sRuntime.podName) - this must return the same
// prefix that fallback would, or the precomputed RuntimeRef silently wins
// over it via firstNonEmpty and the k8s-specific naming never takes effect.
func RuntimeRefPrefix(driver string) string {
	if resolveRuntimeDriver(driver) == RuntimeDriverK8s {
		return "agent-compose-sandbox-"
	}
	return "agent-compose-"
}

func resolveSandboxRuntimeDriver(value, fallback string) (string, error) {
	input := value
	if strings.TrimSpace(input) == "" {
		input = fallback
	}
	driver := resolveRuntimeDriver(input)
	if err := validateRuntimeDriver(driver); err != nil {
		return "", err
	}
	return driver, nil
}

func ResolveSandboxRuntimeDriver(value, fallback string) (string, error) {
	return resolveSandboxRuntimeDriver(value, fallback)
}

func defaultGuestImageForDriver(config *appconfig.Config, driver string) string {
	switch resolveRuntimeDriver(driver) {
	case RuntimeDriverMicrosandbox:
		return config.MicrosandboxDefaultImage
	case RuntimeDriverDocker:
		return firstNonEmpty(config.DockerDefaultImage, config.DefaultImage)
	case RuntimeDriverK8s:
		return firstNonEmpty(config.K8sDefaultImage, config.DefaultImage)
	}
	return config.DefaultImage
}

func DefaultGuestImageForDriver(config *appconfig.Config, driver string) string {
	return defaultGuestImageForDriver(config, driver)
}

func runtimeHomeForDriver(config *appconfig.Config, driver string) string {
	switch resolveRuntimeDriver(driver) {
	case RuntimeDriverMicrosandbox:
		return config.MicrosandboxHome
	case RuntimeDriverDocker:
		return config.DockerHome
	case RuntimeDriverK8s:
		return config.K8sHome
	}
	return config.BoxliteHome
}

func RuntimeHomeForDriver(config *appconfig.Config, driver string) string {
	return runtimeHomeForDriver(config, driver)
}
