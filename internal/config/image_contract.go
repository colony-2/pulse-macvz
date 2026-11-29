package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
)

// ColdImageContract changes when preparation or handoff prerequisites change.
// It excludes capacity, owner, credentials and resolved c2j revisions: those do
// not invalidate an otherwise usable image. upgrade explicitly updates c2j.
const ColdImageContract = "cold-v1-machine-id-gic-health"

func (c Config) BaseContract(b Base) string {
	caps := slices.Clone(b.Capabilities)
	// KVM is advertised dynamically after checking the host, not a configuration option.
	caps = slices.DeleteFunc(caps, func(s string) bool { return s == "kvm" })
	slices.Sort(caps)
	engines := []string{}
	for _, g := range c.Slots {
		if g.Base == b.Name && g.DockerProfile != "" {
			ep := c.Engine(g.DockerProfile)
			engines = append(engines, c.EngineContract(ep.Name))
		}
	}
	slices.Sort(engines)
	engines = slices.Compact(engines)
	return contractHash([]any{ColdImageContract, b.Name, b.Image, b.OS, b.OSVersion, b.Architecture(), caps, engines, MacOSDiskPolicy})
}
func (c Config) EngineContract(name string) string {
	ep := c.Engine(name)
	return contractHash([]any{ColdImageContract, ep.Image, ep.EngineVersion})
}
func contractHash(v any) string {
	data, _ := json.Marshal(v)
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}
