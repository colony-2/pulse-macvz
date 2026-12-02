package macvz

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/colony-2/pulse-macvz/internal/config"
	engine "github.com/colony-2/pulse-macvz/internal/provider"
	"github.com/colony-2/pulse-macvz/internal/vz"
)

type VZConfig = config.VZ

// RunnerMain dispatches private VM/bridge invocations and exits, or returns for
// ordinary host invocations. Call it before other work in main. The executable
// needs com.apple.security.virtualization=true in its code-signing entitlements.
func RunnerMain() { vz.RunnerMain() }

// NewVZ constructs the native Virtualization.framework provider.
// Close leaves VMs running for recovery by the next runtime.
func NewVZ(c Config, options VZConfig) (*Runtime, error) {
	return newVZ(c, options, false)
}

// NewVZImageBuilder prepares only cold base images under an independent owner.
// Callers publish a validated generation explicitly; this never drains a server.
// Each builder starts a fresh bounded preparation retry budget for that owner.
func NewVZImageBuilder(c Config, options VZConfig) (*Runtime, error) {
	return newVZ(c, options, true)
}

func newVZ(c Config, options VZConfig, builder bool) (*Runtime, error) {
	c, err := prepare(c)
	if err != nil {
		return nil, err
	}
	if options.Home == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		options.Home = filepath.Join(home, ".pulse", "vz")
	}
	if !filepath.IsAbs(options.Home) {
		return nil, ErrConfig
	}
	options.Home = filepath.Clean(options.Home)
	if c.NeedsDockerEndpoint() {
		if err = options.DockerEndpoint.Validate(); err != nil {
			return nil, err
		}
	}
	b, err := vz.New(options, c)
	if err != nil {
		return nil, err
	}
	for _, base := range c.Bases {
		if base.OS == "linux" {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			features, err := vz.RunnerFeatures(ctx, options.Runner)
			cancel()
			if err != nil {
				b.Close()
				return nil, err
			}
			c = vz.WithCapabilities(c, features)
			break
		}
	}
	settings := config.Settings{Config: c, OnDemand: !builder, ImagesOnly: builder, Kind: "vz", Endpoint: options.Home, Worker: "local", DockerEndpoint: options.DockerEndpoint}
	if builder {
		if err := b.BeginPreparationAttempt(context.Background()); err != nil {
			b.Close()
			return nil, err
		}
	}
	store, err := engine.OpenVMStore(c.StateDir, settings.Scope(), b)
	if err != nil {
		b.Close()
		return nil, err
	}
	return newRuntime(engine.Attach(settings, b, store), c), nil
}
